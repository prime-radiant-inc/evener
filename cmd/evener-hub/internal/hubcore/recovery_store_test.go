package hubcore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/cmd/evener-hub/internal/daemonprocess"
	"primeradiant.com/evener/cmd/evener-hub/internal/testperm"
)

func TestPersistentRecoverySurvivesRecreationAndClearsOnlyItsGroup(t *testing.T) {
	root := t.TempDir()
	locks, err := NewPersistentResumeLocks(root)
	if err != nil {
		t.Fatal(err)
	}
	finish := locks.BeginForceStop([]string{"A", "B"})
	if _, err := locks.PersistForceStop([]string{"A", "B"}, "B", daemonprocess.Target{}); err != nil {
		t.Fatal(err)
	}
	finish.Finish(false) // Committed intent survives a failed signal.
	locks, err = NewPersistentResumeLocks(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"A", "B"} {
		if state := locks.RecoveryState(id); !state.ResumeRequired || state.Stopping != 0 || state.ResumeSessionID != "B" {
			t.Fatalf("lost intent %s: %+v", id, state)
		}
	}
	finish = locks.BeginForceStop([]string{"B", "C"})
	if _, err := locks.PersistForceStop([]string{"B", "C"}, "C", daemonprocess.Target{}); err != nil {
		t.Fatal(err)
	}
	finish.Finish(true)
	locks, err = NewPersistentResumeLocks(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := locks.ExplicitResumeCompleted("A", locks.RecoveryState("A").Epoch); err != nil {
		t.Fatal(err)
	}
	locks, err = NewPersistentResumeLocks(root)
	if err != nil {
		t.Fatal(err)
	}
	if locks.RecoveryState("A").ResumeRequired || !locks.RecoveryState("B").ResumeRequired || !locks.RecoveryState("C").ResumeRequired {
		t.Fatal("older group clear removed newer overlap")
	}
	if err := locks.ExplicitResumeCompleted("B", locks.RecoveryState("B").Epoch); err != nil {
		t.Fatal(err)
	}
	locks, err = NewPersistentResumeLocks(root)
	if err != nil {
		t.Fatal(err)
	}
	if locks.RecoveryState("B").ResumeRequired || locks.RecoveryState("C").ResumeRequired {
		t.Fatal("explicit resume failed to durably clear aliases")
	}
}

func TestPersistentRecoveryRejectsCorruptAuthority(t *testing.T) {
	for _, raw := range []string{`{"version":2,"records":[]}`, `{"version":3,"records":[{"alias":"A","group":"one","session_id":"A","exit_confirmed":true},{"alias":"B","group":"one","session_id":"A","exit_confirmed":false}]}`, `{`, `{"version":1,"records":[]}`, `{"version":3,"records":[],"unknown":true}`, `{"version":3,"records":[{"alias":"A","group":"one"}]}`, `{"version":3,"records":[{"alias":"A","group":"one","session_id":"A"},{"alias":"B","group":"one","session_id":"B"}]}`, `{"version":3,"records":[]} {}`, `{"version":3,"records":[{"alias":"A","group":"","session_id":"A"}]}`, `{"version":3,"records":[{"alias":"A","group":"one","session_id":"A"},{"alias":"A","group":"two","session_id":"A"}]}`} {
		t.Run(raw, func(t *testing.T) {
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, "recovery"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "recovery", "state.json"), []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := NewPersistentResumeLocks(root); err == nil {
				t.Fatal("corrupt authority silently reset")
			}
		})
	}
	if _, err := NewPersistentResumeLocks(""); err == nil {
		t.Fatal("persistent constructor accepted missing root")
	}
}

func TestPersistentRecoveryWriteFailurePolicy(t *testing.T) {
	for _, persistClear := range []bool{false, true} {
		for _, renamed := range []bool{false, true} {
			t.Run(map[bool]string{false: "intent", true: "clear"}[persistClear]+map[bool]string{false: " before rename", true: " after rename"}[renamed], func(t *testing.T) {
				root := t.TempDir()
				locks, err := NewPersistentResumeLocks(root)
				if err != nil {
					t.Fatal(err)
				}
				finish := locks.BeginForceStop([]string{"A", "B"})
				if persistClear {
					if _, err := locks.PersistForceStop([]string{"A", "B"}, "B", daemonprocess.Target{}); err != nil {
						t.Fatal(err)
					}
					finish.Finish(true)
				}
				boom := errors.New("disk failure")
				fail := func() error { return boom }
				if renamed {
					locks.store.faults.AfterRename = fail
				} else {
					locks.store.faults.BeforeRename = fail
				}
				if persistClear {
					err = locks.ExplicitResumeCompleted("A", locks.RecoveryState("A").Epoch)
				} else {
					_, err = locks.PersistForceStop([]string{"A", "B"}, "B", daemonprocess.Target{})
					finish.Finish(false)
				}
				if !errors.Is(err, boom) {
					t.Fatalf("lost write error: %v", err)
				}
				if state := locks.RecoveryState("A"); state.ResumeRequired && state.ResumeSessionID != "B" {
					t.Fatalf("memory lost target after uncertain write: %+v", state)
				}
				if got := locks.RecoveryState("A").ResumeRequired; got != (persistClear || renamed) {
					t.Fatalf("memory obligation=%v", got)
				}
				reopened, err := NewPersistentResumeLocks(root)
				if err != nil {
					t.Fatal(err)
				}
				if state := reopened.RecoveryState("A"); state.ResumeRequired && state.ResumeSessionID != "B" {
					t.Fatalf("disk lost target after uncertain write: %+v", state)
				}
				wantDisk := renamed != persistClear
				if got := reopened.RecoveryState("A").ResumeRequired; got != wantDisk {
					t.Fatalf("reopened obligation=%v want=%v", got, wantDisk)
				}
				locks.store.faults = recoveryStoreFaults{}
				if persistClear {
					if err := locks.ExplicitResumeCompleted("A", locks.RecoveryState("A").Epoch); err != nil {
						t.Fatal(err)
					}
					if locks.RecoveryState("A").ResumeRequired {
						t.Fatal("clear retry retained fence")
					}
				}
			})
		}
	}
}

func TestRecoveryAdmissionRemainsResponsiveDuringDurableClear(t *testing.T) {
	root := t.TempDir()
	locks, err := NewPersistentResumeLocks(root)
	if err != nil {
		t.Fatal(err)
	}
	finish := locks.BeginForceStop([]string{"A", "B"})
	if _, err := locks.PersistForceStop([]string{"A", "B"}, "B", daemonprocess.Target{}); err != nil {
		t.Fatal(err)
	}
	finish.Finish(true)
	entered, release := make(chan struct{}), make(chan struct{})
	locks.store.faults.BeforeRename = func() error { close(entered); <-release; return nil }
	done := make(chan error, 1)
	go func() { done <- locks.ExplicitResumeCompleted("A", locks.RecoveryState("A").Epoch) }()
	<-entered
	admission := make(chan *ForceStopFence, 1)
	go func() {
		next := locks.BeginForceStop([]string{"B", "C"})
		_ = locks.RecoverySequence()
		_ = locks.RecoveryState("B")
		admission <- next
	}()
	var fenceNew *ForceStopFence
	select {
	case fenceNew = <-admission:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("disk clear blocked admission")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !locks.RecoveryState("B").ResumeRequired || locks.RecoveryState("B").Stopping != 1 {
		t.Fatal("old clear removed newer memory fence")
	}
	locks.store.faults = recoveryStoreFaults{}
	if _, err := locks.PersistForceStop([]string{"B", "C"}, "C", daemonprocess.Target{}); err != nil {
		t.Fatal(err)
	}
	fenceNew.Finish(true)
	reopened, err := NewPersistentResumeLocks(root)
	if err != nil {
		t.Fatal(err)
	}
	if reopened.RecoveryState("A").ResumeRequired || !reopened.RecoveryState("B").ResumeRequired || !reopened.RecoveryState("C").ResumeRequired {
		t.Fatal("new commit lost overlap after held clear")
	}
}

// recoverySyncFS observes real directory and temp-file sync boundaries while
// retaining ordinary file contents and atomic rename behavior.
type recoverySyncFS struct {
	afero.Fs
	sync func(string) error
}
type recoverySyncFile struct {
	afero.File
	sync func(string) error
}

func (f recoverySyncFile) Sync() error {
	if err := f.sync(f.Name()); err != nil {
		return err
	}
	return f.File.Sync()
}
func (fs recoverySyncFS) Open(name string) (afero.File, error) {
	file, err := fs.Fs.Open(name)
	if err != nil {
		return nil, err
	}
	return recoverySyncFile{file, fs.sync}, nil
}
func (fs recoverySyncFS) OpenFile(name string, flag int, mode os.FileMode) (afero.File, error) {
	file, err := fs.Fs.OpenFile(name, flag, mode)
	if err != nil {
		return nil, err
	}
	return recoverySyncFile{file, fs.sync}, nil
}

func TestRecoveryIntentRequiresFileAndDirectoryDurability(t *testing.T) {
	for _, stage := range []string{"new directory parent", "temporary file", "renamed directory"} {
		t.Run(stage, func(t *testing.T) {
			base := afero.NewMemMapFs()
			boom := errors.New("sync unsupported")
			fail := true
			observed := map[string]int{}
			fs := recoverySyncFS{Fs: base, sync: func(path string) error {
				observed[path]++
				matches := stage == "new directory parent" && path == "/state" || stage == "temporary file" && strings.Contains(filepath.Base(path), ".tmp-") || stage == "renamed directory" && path == "/state/recovery"
				if fail && matches {
					return boom
				}
				return nil
			}}
			store, err := openRecoveryStore(fs, "/state")
			if err != nil {
				t.Fatal(err)
			}
			locks := NewResumeLocks()
			locks.store = store
			finish := locks.BeginForceStop([]string{"A"})
			if _, err := locks.PersistForceStop([]string{"A"}, "A", daemonprocess.Target{}); !errors.Is(err, boom) {
				t.Fatalf("sync failure did not prohibit signal: %v", err)
			}
			if got := locks.RecoveryState("A").ResumeRequired; got != (stage == "renamed directory") {
				t.Fatalf("uncertain intent memory=%v", got)
			}
			fail = false
			if _, err := locks.PersistForceStop([]string{"A"}, "A", daemonprocess.Target{}); err != nil {
				t.Fatal(err)
			}
			finish.Finish(false)
			if observed["/"] == 0 || observed["/state"] < 2 || observed["/state/recovery"] == 0 {
				t.Fatalf("missing first-use or retry directory syncs: %v", observed)
			}
			reopened, err := openRecoveryStore(base, "/state")
			if err != nil || reopened.state["A"].Group == "" {
				t.Fatalf("retry did not preserve intent: store=%+v err=%v", reopened, err)
			}
		})
	}
}

func TestExplicitResumeDoesNotClearChangedEpoch(t *testing.T) {
	locks, err := NewPersistentResumeLocks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	finish := locks.BeginForceStop([]string{"A"})
	if _, err := locks.PersistForceStop([]string{"A"}, "A", daemonprocess.Target{}); err != nil {
		t.Fatal(err)
	}
	finish.Finish(true)
	epoch := locks.RecoveryState("A").Epoch
	finish = locks.BeginForceStop([]string{"A"})
	if _, err := locks.PersistForceStop([]string{"A"}, "A", daemonprocess.Target{}); err != nil {
		t.Fatal(err)
	}
	finish.Finish(true)
	if err := locks.ExplicitResumeCompleted("A", epoch); err != nil {
		t.Fatal(err)
	}
	if !locks.RecoveryState("A").ResumeRequired {
		t.Fatal("stale completion cleared newer durable intent")
	}
}

func TestPersistentRecoveryFailsOnUnreadableState(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "recovery", "state.json"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := NewPersistentResumeLocks(root); err == nil {
		t.Fatal("unreadable authority silently reset")
	}
}

func TestRecoveryIntentNormalizesAliasesAndPreservesMemorySemantics(t *testing.T) {
	locks := NewResumeLocks()
	finish := locks.BeginForceStop([]string{"A", "B"})
	if _, err := locks.PersistForceStop([]string{"B", "A", "B"}, "B", daemonprocess.Target{}); err != nil {
		t.Fatal(err)
	}
	finish.Finish(false)
	if !locks.RecoveryState("A").ResumeRequired || !locks.RecoveryState("B").ResumeRequired {
		t.Fatal("failed signal discarded committed memory intent")
	}
	if err := locks.ExplicitResumeCompleted("A", locks.RecoveryState("A").Epoch); err != nil {
		t.Fatal(err)
	}
	if locks.RecoveryState("A").ResumeRequired || locks.RecoveryState("B").ResumeRequired {
		t.Fatal("memory aliases failed to clear")
	}
	for _, aliases := range [][]string{nil, {""}, {"../A"}, {" local:A "}} {
		if _, err := locks.PersistForceStop(aliases, "A", daemonprocess.Target{}); err == nil {
			t.Fatalf("invalid authority accepted: %v", aliases)
		}
	}
}

func TestRecoveryPersistenceUnderTraversalOnlyAncestor(t *testing.T) {
	testperm.RequireUnreadablePathEnforced(t)
	ancestor := t.TempDir()
	root := filepath.Join(ancestor, "hub")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ancestor, 0111); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chmod(ancestor, 0700); err != nil {
			t.Error(err)
		}
	}()
	locks, err := NewPersistentResumeLocks(root)
	if err != nil {
		t.Fatal(err)
	}
	finish := locks.BeginForceStop([]string{"A"})
	defer finish.Finish(false)
	if _, err := locks.PersistForceStop([]string{"A"}, "A", daemonprocess.Target{}); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewPersistentResumeLocks(root)
	if err != nil {
		t.Fatal(err)
	}
	if !reopened.RecoveryState("A").ResumeRequired {
		t.Fatal("persisted obligation missing")
	}
}

func TestRecoveryTargetMustBeVerifiedAlias(t *testing.T) {
	locks := NewResumeLocks()
	for _, target := range []string{"", "../A", "other"} {
		if _, err := locks.PersistForceStop([]string{"A", "B"}, target, daemonprocess.Target{}); err == nil {
			t.Fatalf("accepted unverified target %q", target)
		}
	}
}

func TestRecoveryTargetSurvivesPartialGroupOverlap(t *testing.T) {
	root := t.TempDir()
	locks, err := NewPersistentResumeLocks(root)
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
	locks, err = NewPersistentResumeLocks(root)
	if err != nil {
		t.Fatal(err)
	}
	if state := locks.RecoveryState("B"); !state.ResumeRequired || state.ResumeSessionID != "A" {
		t.Fatalf("partial old group lost target: %+v", state)
	}
	if state := locks.RecoveryState("A"); !state.ResumeRequired || state.ResumeSessionID != "C" {
		t.Fatalf("new group lost target: %+v", state)
	}
	if err := locks.ExplicitResumeCompleted("B", locks.RecoveryState("B").Epoch); err != nil {
		t.Fatal(err)
	}
	locks, err = NewPersistentResumeLocks(root)
	if err != nil {
		t.Fatal(err)
	}
	if locks.RecoveryState("B").ResumeRequired || locks.RecoveryState("A").ResumeSessionID != "C" || locks.RecoveryState("C").ResumeSessionID != "C" {
		t.Fatal("old clear changed newer target")
	}
}

func TestFailedOverlappingStopPreservesCommittedGroup(t *testing.T) {
	for _, renamed := range []bool{false, true} {
		t.Run(map[bool]string{false: "before rename", true: "after rename"}[renamed], func(t *testing.T) {
			locks, err := NewPersistentResumeLocks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			finish := locks.BeginForceStop([]string{"A", "B"})
			if _, err := locks.PersistForceStop([]string{"A", "B"}, "B", daemonprocess.Target{}); err != nil {
				t.Fatal(err)
			}
			finish.Finish(true)
			oldEpoch := locks.RecoveryState("B").Epoch
			finish = locks.BeginForceStop([]string{"B", "C"})
			boom := errors.New("disk failure")
			if renamed {
				locks.store.faults.AfterRename = func() error { return boom }
			} else {
				locks.store.faults.BeforeRename = func() error { return boom }
			}
			if _, err := locks.PersistForceStop([]string{"B", "C"}, "C", daemonprocess.Target{}); !errors.Is(err, boom) {
				t.Fatalf("write error=%v", err)
			}
			finish.Finish(false)
			wantTarget := "B"
			if renamed {
				wantTarget = "C"
			}
			if got := locks.RecoveryState("B").ResumeSessionID; got != wantTarget {
				t.Fatalf("committed target=%q want=%q", got, wantTarget)
			}
			if got := locks.RecoveryState("C").ResumeRequired; got != renamed {
				t.Fatalf("overlapping obligation=%v want=%v", got, renamed)
			}
			locks.store.faults = recoveryStoreFaults{}
			if err := locks.ExplicitResumeCompleted("B", oldEpoch); err != nil {
				t.Fatal(err)
			}
			if !locks.RecoveryState("B").ResumeRequired {
				t.Fatal("old epoch cleared recovery")
			}
			if err := locks.ExplicitResumeCompleted("B", locks.RecoveryState("B").Epoch); err != nil {
				t.Fatal(err)
			}
			if got := locks.RecoveryState("A").ResumeRequired; got != renamed {
				t.Fatalf("original group obligation=%v want=%v", got, renamed)
			}
			if locks.RecoveryState("C").ResumeRequired {
				t.Fatal("new group alias remained after its resume")
			}
		})
	}
}

func TestConfirmedExitPersistenceFailureRetainsAdmissionFence(t *testing.T) {
	for _, renamed := range []bool{false, true} {
		t.Run(map[bool]string{false: "before rename", true: "after rename"}[renamed], func(t *testing.T) {
			root := t.TempDir()
			locks, err := NewPersistentResumeLocks(root)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := locks.PersistForceStop([]string{"A", "B"}, "B", daemonprocess.Target{}); err != nil {
				t.Fatal(err)
			}
			fail := func() error { return errors.New("disk failure") }
			if renamed {
				locks.store.faults.AfterRename = fail
			} else {
				locks.store.faults.BeforeRename = fail
			}
			if err := locks.ConfirmForceStop("B"); err == nil {
				t.Fatal("expected confirmation persistence error")
			}
			for _, id := range []string{"A", "B"} {
				if state := locks.RecoveryState(id); !state.ResumeRequired || state.ExitConfirmed {
					t.Fatalf("failed persistence released %s: %+v", id, state)
				}
			}
			locks.store.faults = recoveryStoreFaults{}
			if err := locks.ConfirmForceStop("B"); err != nil {
				t.Fatal(err)
			}
			locks, err = NewPersistentResumeLocks(root)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"A", "B"} {
				if state := locks.RecoveryState(id); !state.ResumeRequired || !state.ExitConfirmed {
					t.Fatalf("confirmation lost %s: %+v", id, state)
				}
			}
		})
	}
}

// OwnerStartedAt marshals with its zone offset, and each record's time.Parse
// builds a fresh FixedZone for non-UTC offsets, so struct equality misjudges
// two identical records of one group as conflicting. The group-consistency
// check must compare times with Equal.
func TestRecoveryStoreLoadsGroupWithNonUTCOwnerTime(t *testing.T) {
	root := t.TempDir()
	locks, err := NewPersistentResumeLocks(root)
	if err != nil {
		t.Fatal(err)
	}
	owner := daemonprocess.Target{
		PID: 4242, SessionID: "B", StateDir: t.TempDir(),
		StartedAt: time.Date(2026, 9, 19, 12, 0, 0, 0, time.FixedZone("fixture", 3600)),
	}
	if _, err := locks.PersistForceStop([]string{"A", "B"}, "B", owner); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewPersistentResumeLocks(root)
	if err != nil {
		t.Fatalf("identical group records misjudged as conflicting: %v", err)
	}
	got, ok := reopened.RecoveryOwner("A")
	if !ok || got.PID != owner.PID || !got.StartedAt.Equal(owner.StartedAt) {
		t.Fatalf("owner identity did not round-trip: %+v ok=%v", got, ok)
	}
}
