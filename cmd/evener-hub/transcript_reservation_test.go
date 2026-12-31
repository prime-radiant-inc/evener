//go:build linux || darwin

package hub

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
)

func reservationFamily(t *testing.T, n int) (*projectDeleteFixture, []hubcore.PastEntry) {
	t.Helper()
	ids := projectDeleteCanonicalSessionIDs[:n]
	f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{
		stateInProject: true, hubStateRoot: true, memoryPast: true, noStores: true,
	}, ids...)
	f.web.cfg.RunDir = t.TempDir()
	var members []hubcore.PastEntry
	for _, id := range ids {
		member, ok := f.past.FindIndexed(id)
		if !ok {
			t.Fatal(id)
		}
		members = append(members, member)
		if err := os.WriteFile(schema.SessionAPILogPath(f.stateDir, id), []byte("partial"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return f, members
}

func checkReservation(t *testing.T, web *WebServer, members []hubcore.PastEntry, want bool) {
	t.Helper()
	release, err := tryTranscriptReservations(t.Context(), web, members)
	if release != nil {
		release()
	}
	if (err == nil) != want || (release != nil) != want {
		t.Fatalf("reservation granted=%t err=%v, want granted=%t", release != nil, err, want)
	}
}

func TestTranscriptReservationSavedFork(t *testing.T) {
	f := newTranscriptCatchupStore(t)
	dir, parent := f.bucket(transcriptFamilyProjectA), identifier.MustNewSessionID()
	f.idle(dir, parent, schema.SessionMeta{})
	id, err := agent.ForkSession(dir, parent, 1, strings.Repeat("edited", 16384), "")
	if err != nil {
		t.Fatal(err)
	}
	web := f.web()
	entries, _ := web.cfg.Past.Installed()
	members, err := resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, dir, id))
	if err != nil {
		t.Fatal(err)
	}
	logPath := schema.SessionAPILogPath(dir, id)
	path := schema.SessionTranscriptPath(dir, id)
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	var codec transcript.IdleBatch
	published, err := codec.ArchiveIdle(t.Context(), path, id, time.Now(), func(publish func() error) error {
		release, err := tryTranscriptReservations(t.Context(), web, members)
		if err != nil {
			return err
		}
		defer release()
		return publish()
	})
	if !published || err != nil {
		t.Fatalf("saved fork: published=%v err=%v", published, err)
	}
	if _, err := os.Lstat(logPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected fork API log: %v", err)
	}
	owner, err := llm.NewSessionAPILogger(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.ReserveSession(id); err != nil {
		t.Fatal(err)
	}
	checkReservation(t, web, members, false)
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	reserve, closeLog, err := cmdutil.AttachSessionAPILogger(t.Context(), llm.NewClient(), dir, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := reserve(id); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	checkReservation(t, web, members, false)
	if err := closeLog(); err != nil {
		t.Fatal(err)
	}
	unlock, applied, err := schema.AcquireSessionLivelock(dir, id)
	if err != nil || !applied {
		t.Fatalf("native livelock: %v", err)
	}
	unlock()
	checkReservation(t, web, members, false)
}

func TestTranscriptReservationFamily(t *testing.T) {
	f, members := reservationFamily(t, 2)
	first, last := members[0].Row().ID, members[1].Row().ID
	path := schema.SessionAPILogPath(f.stateDir, first)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := llm.NewSessionAPILogger(f.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if err := owner.ReserveSession(last); err != nil {
		t.Fatal(err)
	}
	checkReservation(t, f.web, members, false)
	checkReservation(t, f.web, members[:1], true)
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	admit, _, err := schema.AdmitTranscript(t.Context(), f.stateDir, last)
	if err != nil {
		t.Fatal(err)
	}
	checkReservation(t, f.web, members, false)
	admit()
	lock := f.web.lockForSession(last)
	lock.Lock()
	checkReservation(t, f.web, members, false)
	lock.Unlock()
	claim, created := f.web.cfg.ResumeLocks.ClaimPendingLaunch(last, time.Minute)
	if !created {
		t.Fatal("no pending launch")
	}
	checkReservation(t, f.web, members, false)
	claim.Settle(rendezvous.Entry{}, nil)
	release, err := tryTranscriptReservations(t.Context(), f.web, members)
	if err != nil {
		t.Fatal(err)
	}
	for _, member := range members {
		id := member.Row().ID
		if f.web.lockForSession(id).TryLock() {
			t.Fatal("resume token free", id)
		}
		logger, err := llm.NewSessionAPILogger(f.stateDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := logger.ReserveSession(id); !errors.Is(err, llm.ErrAPILogTargetLocked) {
			t.Fatalf("unreserved log %s: %v", id, err)
		}
		if err := logger.Close(); err != nil {
			t.Fatal(err)
		}
	}
	release()
	checkReservation(t, f.web, members, true)
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() {
		t.Fatalf("log identity or permissions changed: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "partial" {
		t.Fatalf("log changed: %q, %v", data, err)
	}
}

func TestTranscriptReservationOwnershipProtocols(t *testing.T) {
	f, members := reservationFamily(t, 2)
	rootUnlock, applied, err := schema.AcquireSessionLivelock(f.stateDir, members[0].Row().ID)
	if err != nil || !applied {
		t.Fatalf("native livelock: %v", err)
	}
	checkReservation(t, f.web, members, false)
	rootUnlock()
	id := members[1].Row().ID
	path := schema.SessionAPILogPath(f.stateDir, id)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	meta := schema.SessionMeta{ID: id, ParentSessionID: members[0].Row().ID}
	members[1] = hubcore.NewPastEntryFromMeta(meta, f.stateDir)
	checkReservation(t, f.web, members, false)
	meta.ACPHarness = "acp"
	members[1] = hubcore.NewPastEntryFromMeta(meta, f.stateDir)
	checkReservation(t, f.web, members, false)
	unlock, applied, err := schema.AcquireSessionLivelock(f.stateDir, id)
	if err != nil || !applied {
		t.Fatalf("livelock: %v", err)
	}
	checkReservation(t, f.web, members, false)
	unlock()
	checkReservation(t, f.web, members, true)
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created owner log", err)
	}
	if err := os.Symlink(schema.SessionAPILogPath(f.stateDir, members[0].Row().ID), path); err != nil {
		t.Fatal(err)
	}
	checkReservation(t, f.web, members, false)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	checkReservation(t, f.web, members, false)
}

func TestTranscriptReservationReboundLog(t *testing.T) {
	f, members := reservationFamily(t, 1)
	path := schema.SessionAPILogPath(f.stateDir, members[0].Row().ID)
	opened, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	before, err := opened.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := lockTranscriptOwner(opened, before); err == nil {
		t.Fatal("accepted replaced log")
	}
	other, err := os.Open(path + ".old")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := unix.Flock(int(other.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatalf("rejected log still reserved: %v", err)
	}
	if err := os.Link(path, path+".second"); err != nil {
		t.Fatal(err)
	}
	checkReservation(t, f.web, members, false)
}

func TestTranscriptReservationEvidence(t *testing.T) {
	f, members := reservationFamily(t, 1)
	id := members[0].Row().ID
	cfg := &f.web.cfg
	other := projectDeleteCanonicalSessionIDs[1]
	cfg.Roster = hubcore.NewRosterWithEntries(hubcore.LiveEntry{SessionID: other})
	checkReservation(t, f.web, members, true)
	entry := rendezvous.Entry{PID: os.Getpid(), SessionID: other, StateDir: f.stateDir, Agent: strings.Repeat("n", 64<<10)}
	live := hubcore.LiveEntry{Entry: entry, SessionID: other, RunningSubagentIDs: []string{id}}
	cfg.Roster = hubcore.NewRosterWithEntries(live)
	checkReservation(t, f.web, members, false)
	live.Crashed = true
	cfg.Roster = hubcore.NewRosterWithEntries(live)
	checkReservation(t, f.web, members, true)
	write := func() {
		t.Helper()
		if _, err := rendezvous.Write(cfg.RunDir, entry); err != nil {
			t.Fatal(err)
		}
	}
	write()
	checkReservation(t, f.web, members, true)
	entry.WorkspaceRef = localAppRef(id)
	write()
	checkReservation(t, f.web, members, false)
	if err := rendezvous.Remove(cfg.RunDir, entry.PID); err != nil {
		t.Fatal(err)
	}
	entry.PID = 1<<31 - 1
	write()
	checkReservation(t, f.web, members, true)
	if err := os.WriteFile(rendezvous.ArtifactPath(cfg.RunDir, os.Getpid()), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	checkReservation(t, f.web, members, false)
	cfg.RunDir = t.TempDir()
	if err := unix.Mkfifo(rendezvous.ArtifactPath(cfg.RunDir, os.Getpid()), 0o600); err != nil {
		t.Fatal(err)
	}
	checkReservation(t, f.web, members, false)
	cfg.RunDir = filepath.Join(t.TempDir(), "missing")
	checkReservation(t, f.web, members, false)
	cfg.RunDir = t.TempDir()
	marker := filepath.Join(schema.SessionsDir(f.stateDir), id+schema.SessionMetaTombstoneSuffix)
	if err := os.Symlink("absent", marker); err != nil {
		t.Fatal(err)
	}
	checkReservation(t, f.web, members, false)
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.DeletionStore.BeginSession(f.project.ID, hubcore.DeletionTarget{ThreadID: id, Ref: localAppRef(id)}); err != nil {
		t.Fatal(err)
	}
	checkReservation(t, f.web, members, false)
}

func TestTranscriptReservationBadLivelock(t *testing.T) {
	f, members := reservationFamily(t, 1)
	id := members[0].Row().ID
	if err := unix.Mkfifo(schema.SessionLivelockPath(f.stateDir, id), 0o600); err != nil {
		t.Fatal(err)
	}
	checkReservation(t, f.web, members, false)
}

func TestTranscriptReservationForeground(t *testing.T) {
	for _, activity := range []string{"delete", "launch"} {
		t.Run(activity, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f, members := reservationFamily(t, 1)
				id := members[0].Row().ID
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				if _, err := tryTranscriptReservations(ctx, f.web, members); !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				release, err := tryTranscriptReservations(t.Context(), f.web, members)
				if err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() {
					if activity == "delete" {
						res, err := f.web.sessionDelete(t.Context(), appwire.SessionDeleteParams{Ref: localAppRef(id)})
						if err == nil && (len(res.Deleted) != 1 || res.Deleted[0] != id) {
							err = errors.New("deletion skipped")
						}
						done <- err
						return
					}
					leave, waited, err := schema.AdmitTranscript(t.Context(), f.stateDir, id)
					if err == nil {
						defer leave()
						if !waited {
							err = errors.New("bypassed publication")
						} else if owner, openErr := llm.NewSessionAPILogger(f.stateDir); openErr != nil {
							err = openErr
						} else {
							err = errors.Join(owner.ReserveSession(id), owner.Close())
						}
					}
					done <- err
				}()
				synctest.Wait()
				select {
				case err := <-done:
					t.Fatalf("foreground ended before release: %v", err)
				default:
				}
				release()
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}
