package branch

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

type wrappedForkFS struct{ afero.Fs }

func (wrappedForkFS) Name() string { return "MemMapFS" }

func (fs wrappedForkFS) Open(name string) (afero.File, error) {
	f, err := fs.Fs.Open(name)
	if err != nil {
		return nil, err
	}
	return struct{ afero.File }{f}, nil
}

func TestForkReadsArchivedParent(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	const parent = "02wMz5Txv1C3Hut0M8GCeD"
	path, _ := transcripttest.SeedIdle(t, state, parent, schema.NewTurn(schema.TurnUserInput, llm.User("tip")))
	if err := schema.SaveSessionMeta(state, schema.SessionMeta{ID: parent}); err != nil {
		t.Fatal(err)
	}
	archived, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := OriginalInput(state, parent, 2); err != nil || got != "tip" {
		t.Errorf("archived parent input: %q, %v", got, err)
	}
	child, err := Aside(wrappedForkFS{afero.NewOsFs()}, state, parent, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := OriginalInput(state, child, 2); err != nil || got != "tip" {
		t.Fatalf("aside input: %q, %v", got, err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, archived) {
		t.Fatalf("fork changed its archived parent: %v", err)
	}
}

func TestForkResetUnfinishedChild(t *testing.T) {
	// The metadata stripe used for recovery is shared by unrelated sessions.
	state, parent := transcripttest.BuildParentSession(t)
	const child = "02wMz5Txv1C3Hut0M8GCeD"
	path := schema.SessionTranscriptPath(state, child)
	w, err := transcript.NewWriter(path, transcript.Header{SessionID: child, ParentSessionID: parent, CreatedAt: time.Now().UTC(), ProfileID: "openai", Model: "gpt-5.2", WorkingDir: "/tmp/test"})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	created, err := w.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := removeSessionArtifacts(state, child, forkOutput{created: created}); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("sweep with active writer: %v", err)
	}
	fs := wrappedForkFS{afero.NewOsFs()}
	retry := func() (string, error) {
		return Fork(fs, state, parent, 3, "edited", "", Options{ChildID: child})
	}
	if _, err := retry(); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("reset with active writer: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".idle-stage")
	if err := os.WriteFile(stage, []byte("incomplete"), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := retry(); err != nil || got != child {
		t.Fatalf("retry after interrupted fork: %q, %v", got, err)
	}
	if _, err := os.Lstat(stage); !os.IsNotExist(err) {
		t.Fatalf("abandoned stage: %v", err)
	}
	if _, err := retry(); err == nil {
		t.Fatal("replaced a published child")
	}
	if got, err := OriginalInput(state, child, 3); err != nil || got != "edited" {
		t.Fatalf("published fork: %q, %v", got, err)
	}
}

func TestForkRetryBeforeBody(t *testing.T) {
	state, parent := transcripttest.BuildParentSession(t)
	const id = "02wMz5Txv1C3Hut0M8GCeD"
	retry := func() (string, error) {
		return Fork(afero.NewOsFs(), state, parent, 3, "edited", "", Options{ChildID: id})
	}
	check := func(release func(), _ bool, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		got, err := retry()
		if err == nil || got != "" {
			t.Fatalf("claimed an owned child: %s, %v", got, err)
		}
		if _, err := os.Lstat(schema.SessionTranscriptPath(state, id)); !os.IsNotExist(err) {
			t.Fatalf("created transcript under another owner: %v", err)
		}
	}
	check(schema.AcquireSessionLivelock(state, id))
	check(schema.AdmitTranscript(t.Context(), state, id))
	if got, err := retry(); err != nil || got != id {
		t.Fatalf("retry = %s, %v; want %s", got, err, id)
	}
}

func TestForkRollbackKeepsMetadataOwner(t *testing.T) {
	state, parent := transcripttest.BuildParentSession(t)
	id, _ := transcripttest.NewIDWithForkLocks(t, state)
	lock := filepath.Join(schema.SessionsDir(state), id+schema.SessionMetaLockSuffix)
	unlock, err := schema.LockFile(lock)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	before, err := os.Stat(lock)
	if err != nil {
		t.Fatal(err)
	}
	deps := faultingForkDeps(&faultForkWriter{recordFailAt: -1, closeErr: errInjectedForkFault}, nil)
	if _, err := forkWithDeps(afero.NewOsFs(), state, parent, 3, "edited", "", deps, Options{ChildID: id}); !errors.Is(err, errInjectedForkFault) {
		t.Fatal(err)
	}
	if after, err := os.Stat(lock); err != nil || !os.SameFile(before, after) {
		t.Errorf("lost held metadata lock: %v", err)
	}
	if acquired, err := schema.TryWithSessionMetaWriteLock(state, id, func() error { return nil }); err != nil || acquired {
		t.Errorf("second metadata writer: acquired=%v err=%v", acquired, err)
	}
}

type firstForkSaveFS struct {
	afero.Fs
	beforeLock func()
}

func (fs *firstForkSaveFS) Stat(name string) (os.FileInfo, error) {
	// Save already holds the writer stripe when it checks the sessions
	// directory, before it opens the first cross-process lock file.
	if run := fs.beforeLock; run != nil {
		fs.beforeLock = nil
		run()
	}
	return fs.Fs.Stat(name)
}

func TestForkRollbackDuringFirstMetadataSave(t *testing.T) {
	state, parent := transcripttest.BuildParentSession(t)
	const id = "02wMz5Txv1C3Hut0M8GCeD"
	fs := &firstForkSaveFS{Fs: afero.NewOsFs(), beforeLock: func() {
		deps := faultingForkDeps(&faultForkWriter{recordFailAt: -1, closeErr: errInjectedForkFault}, nil)
		if _, err := forkWithDeps(afero.NewOsFs(), state, parent, 3, "edited", "", deps, Options{ChildID: id}); !errors.Is(err, errInjectedForkFault) {
			t.Fatal(err)
		}
	}}
	if err := schema.SaveSessionMetaWithFS(fs, state, schema.SessionMeta{ID: id, ParentSessionID: parent}); err != nil {
		t.Fatal(err)
	}
	if _, err := schema.LoadSessionMeta(state, id); err != nil {
		t.Fatal(err)
	}
	if got, err := OriginalInput(state, id, 3); err != nil || got != "edited" {
		t.Fatalf("child published without its copied turn: %q, %v", got, err)
	}
}

func TestForkChildPublishedDuringCreation(t *testing.T) {
	state, parent := transcripttest.BuildParentSession(t)
	const id = "02wMz5Txv1C3Hut0M8GCeD"
	deps := defaultForkDeps()
	create := deps.newWriter
	deps.newWriter = func(fs afero.Fs, path string, header transcript.Header) (transcriptWriter, error) {
		w, err := create(fs, path, header)
		if err == nil {
			if err := schema.SaveSessionMeta(state, schema.SessionMeta{ID: id}); err != nil {
				t.Fatal(err)
			}
		}
		return w, err
	}
	if _, err := forkWithDeps(afero.NewOsFs(), state, parent, 3, "edited", "", deps, Options{ChildID: id}); err == nil {
		t.Error("published over another metadata writer")
	}
	if got, err := schema.LoadSessionMeta(state, id); err != nil || got.Revision != 1 || got.ParentSessionID != "" {
		t.Fatalf("other publication: revision %d, parent %s, error %v", got.Revision, got.ParentSessionID, err)
	}
}

func TestForkRetryUnderAnotherOwner(t *testing.T) {
	state, parent := transcripttest.BuildParentSession(t)
	id, err := Fork(afero.NewOsFs(), state, parent, 3, "edited", "", Options{})
	if err != nil {
		t.Fatal(err)
	}
	path := schema.SessionTranscriptPath(state, id)
	if err := os.Remove(schema.SessionMetaPath(state, id)); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	check := func() error {
		if _, err := Fork(afero.NewOsFs(), state, parent, 3, "edited", "", Options{ChildID: id}); err == nil {
			t.Error("claimed an owned child")
		}
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, body) {
			t.Fatalf("changed owned transcript: %v", err)
		}
		if _, err := os.Lstat(schema.SessionMetaPath(state, id)); !os.IsNotExist(err) {
			t.Fatalf("published metadata under another owner: %v", err)
		}
		return nil
	}
	if err := schema.WithSessionMetaWriteLock(state, id, check); err != nil {
		t.Fatal(err)
	}
	unlock, err := schema.LockFile(filepath.Join(schema.SessionsDir(state), id+schema.SessionMetaLockSuffix))
	if err != nil {
		t.Fatal(err)
	}
	_ = check()
	unlock()
	body = body[:bytes.IndexByte(body, '\n')+1]
	if err := os.Truncate(path, int64(len(body))); err != nil {
		t.Fatal(err)
	}
	leave, _, err := schema.AdmitTranscript(t.Context(), state, id)
	if err != nil {
		t.Fatal(err)
	}
	_ = check()
	leave()
	release, _, err := schema.AcquireSessionLivelock(state, id)
	if err != nil {
		t.Fatal(err)
	}
	_ = check()
	release()
	if err := os.Link(path, path+".other"); err != nil {
		t.Fatal(err)
	}
	_ = check()
}

func TestForkGuardThroughMetadataSave(t *testing.T) {
	t.Parallel()
	state, parent := transcripttest.BuildParentSession(t)
	deps := defaultForkDeps()
	deps.saveChild = func(fs afero.Fs, dir string, meta schema.SessionMeta, _ bool) error {
		release, err := transcript.GuardRemoval(schema.SessionTranscriptPath(dir, meta.ID))
		if err == nil {
			release()
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatalf("exclusive removal before publication: %v", err)
		}
		return schema.SaveSessionMetaWithFS(fs, dir, meta)
	}
	id, err := forkWithDeps(wrappedForkFS{afero.NewOsFs()}, state, parent, 3, "edited", "", deps, Options{})
	if err != nil {
		t.Fatal(err)
	}
	release, err := transcript.GuardRemoval(schema.SessionTranscriptPath(state, id))
	if err != nil {
		t.Fatalf("exclusive removal after publication: %v", err)
	}
	release()
}

func TestForkRollbackAfterMetadataHandoff(t *testing.T) {
	t.Parallel()
	state, parent := transcripttest.BuildParentSession(t)
	deps := defaultForkDeps()
	deps.saveChild = func(fs afero.Fs, dir string, meta schema.SessionMeta, _ bool) error {
		if err := schema.SaveSessionMetaWithFS(fs, dir, meta); err != nil {
			return err
		}
		meta.ForkLabel = "claimed"
		return schema.SaveSessionMeta(dir, meta)
	}
	var output forkOutput
	id, err := forkWithDeps(afero.NewOsFs(), state, parent, 3, "edited", "", deps, Options{output: &output})
	if err != nil {
		t.Fatal(err)
	}
	if err := removeSessionArtifacts(state, id, output); err == nil {
		t.Error("adopted a republished child as the launch's own output")
	}
	if meta, err := schema.LoadSessionMeta(state, id); err != nil || meta.ForkLabel != "claimed" {
		t.Fatalf("republished child: %q, %v", meta.ForkLabel, err)
	}
}

func TestAsideLaunchRefusesUnpublishedChild(t *testing.T) {
	state, parent := transcripttest.BuildParentSession(t)
	config := schema.ConfigSnapshot{}
	id, err := Aside(afero.NewOsFs(), state, parent, &config, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(schema.SessionMetaPath(state, id)); err != nil {
		t.Fatal(err)
	}
	path := schema.SessionTranscriptPath(state, id)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if rollback, err := PrepareAsideLaunch(state, parent, id, config); err == nil || rollback != nil {
		t.Fatal("fresh launch adopted an interrupted fork")
	}
	if _, err := os.Lstat(schema.SessionMetaPath(state, id)); !os.IsNotExist(err) {
		t.Fatalf("fresh launch published metadata: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("fresh launch changed the interrupted fork: %v", err)
	}
	if got, err := Aside(afero.NewOsFs(), state, parent, &config, Options{ChildID: id}); err != nil || got != id {
		t.Fatalf("keyed retry: %q, %v", got, err)
	}
}

func TestAsideLaunchRollbackDuringMetadataSave(t *testing.T) {
	// The successful rollback needs an uncontended process-wide metadata stripe.
	state, parent := transcripttest.BuildParentSession(t)
	const id = "02wMz5Txv1C3Hut0M8GCeD"
	rollback, err := PrepareAsideLaunch(state, parent, id, schema.ConfigSnapshot{})
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.WithSessionMetaWriteLock(state, id, func() error {
		if err := rollback(); err == nil {
			t.Error("rollback displaced an active metadata publisher")
		}
		_, err := schema.LoadSessionMeta(state, id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := rollback(); err != nil {
		t.Fatal(err)
	}
}

func TestForkRollbackRequiresCreatedHandle(t *testing.T) {
	t.Parallel()
	state, parent := transcripttest.BuildParentSession(t)
	const id = "02wMz5Txv1C3Hut0M8GCeD"
	path := schema.SessionTranscriptPath(state, id)
	deps := faultingForkDeps(&faultForkWriter{recordFailAt: 0}, nil)
	create := deps.newWriter
	var replacement os.FileInfo
	deps.newWriter = func(fs afero.Fs, name string, h transcript.Header) (transcriptWriter, error) {
		w, err := create(fs, name, h)
		if err != nil {
			return nil, err
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path, path+".retired"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
		if replacement, err = os.Stat(path); err != nil {
			t.Fatal(err)
		}
		return w, nil
	}
	if _, err := forkWithDeps(afero.NewOsFs(), state, parent, 3, "edited", "", deps, Options{ChildID: id}); err == nil {
		t.Fatal("published a replaced transcript")
	}
	if got, err := os.Stat(path); err != nil || !os.SameFile(got, replacement) {
		t.Fatalf("rollback removed the replacement: %v", err)
	}
}

func TestForkRollbackPreservesAnotherOwner(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"before-replay", "after-close", "active-writer", "replaced-inode", "symlink", "published-meta"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			state, parent := transcripttest.BuildParentSession(t)
			const id = "02wMz5Txv1C3Hut0M8GCeD"
			path := schema.SessionTranscriptPath(state, id)
			join := func() {
				t.Helper()
				w, _, err := transcript.OpenWriterForSession(path, id)
				if err != nil {
					t.Fatal(err)
				}
				if when == "active-writer" {
					t.Cleanup(func() { _ = w.Close() })
					return
				}
				r, err := w.Record(schema.NewTurn(schema.TurnSteering, llm.User("late")), transcript.RecordOptions{Door: transcript.DoorSynced})
				if err != nil || !r.Recorded {
					t.Fatalf("late record: %v, %v", r.Recorded, err)
				}
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
			}
			deps := defaultForkDeps()
			create := deps.newWriter
			deps.newWriter = func(fs afero.Fs, name string, h transcript.Header) (transcriptWriter, error) {
				w, err := create(fs, name, h)
				if err == nil && when == "before-replay" {
					join()
				}
				return w, err
			}
			var acknowledged []byte
			deps.saveChild = func(fs afero.Fs, dir string, meta schema.SessionMeta, _ bool) error {
				switch when {
				case "after-close", "active-writer":
					join()
				case "published-meta":
					if err := schema.SaveSessionMeta(dir, meta); err != nil {
						t.Fatal(err)
					}
				}
				var err error
				acknowledged, err = os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if when == "replaced-inode" || when == "symlink" {
					if err := os.Rename(path, path+".retired"); err != nil {
						t.Fatal(err)
					}
					if when == "symlink" {
						err = os.Symlink(path+".retired", path)
					} else {
						err = os.WriteFile(path, acknowledged, 0600)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				return errInjectedForkFault
			}
			fs := wrappedForkFS{afero.NewOsFs()}
			if _, err := forkWithDeps(fs, state, parent, 3, "edited", "", deps, Options{ChildID: id}); !errors.Is(err, errInjectedForkFault) {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, acknowledged) {
				t.Errorf("rollback retained %d/%d bytes: %v", len(got), len(acknowledged), err)
			}
			if _, err := Fork(afero.NewOsFs(), state, parent, 3, "retry", "", Options{ChildID: id}); err == nil {
				t.Error("retry overwrote retained child")
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, acknowledged) {
				t.Fatalf("rollback and retry retained %d/%d bytes: %v", len(got), len(acknowledged), err)
			}
			if when == "symlink" {
				if target, err := os.Readlink(path); err != nil || target != path+".retired" {
					t.Fatalf("replacement link: %q, %v", target, err)
				}
			}
		})
	}
}
