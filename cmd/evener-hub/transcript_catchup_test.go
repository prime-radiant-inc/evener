//go:build linux || darwin

package hub

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/internal/testswap"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
)

func newTranscriptCatchupStore(t *testing.T) *transcriptFamilyFixture {
	t.Helper()
	home := testfs.CanonicalTempDir(t)
	t.Setenv("XDG_STATE_HOME", home)
	f := newTranscriptFamilyFixture(t)
	f.root = filepath.Join(home, "evener")
	return f
}

func (f *transcriptFamilyFixture) idle(dir, id string, meta schema.SessionMeta) []byte {
	f.t.Helper()
	return f.idleWithText(dir, id, meta, strings.Repeat("content", 16384))
}

func (f *transcriptFamilyFixture) idleWithText(dir, id string, meta schema.SessionMeta, text string) []byte {
	f.t.Helper()
	f.session(dir, id, meta)
	path := schema.SessionTranscriptPath(dir, id)
	w, _, err := transcript.OpenWriterForSession(path, id)
	if err != nil {
		f.t.Fatal(err)
	}
	turn := schema.NewTurn(schema.TurnUserInput, llm.User(text))
	record, err := w.Record(turn, transcript.RecordOptions{Door: transcript.DoorSynced})
	if err := errors.Join(err, w.Close()); err != nil || !record.Recorded {
		f.t.Fatalf("recorded=%v: %v", record.Recorded, err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(schema.SessionAPILogPath(dir, id), nil, 0o600); err != nil {
		f.t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

func (f *transcriptFamilyFixture) web() *WebServer {
	f.t.Helper()
	return f.webAt(f.root)
}

func (f *transcriptFamilyFixture) webAt(hubRoot string) *WebServer {
	f.t.Helper()
	past := newRebuiltPastIndex(f.t, filepath.Join(f.root, "projects", "*"))
	return NewWebServer(hubcore.WebConfig{
		Past: past, Roster: hubcore.NewRosterWithEntries(), HubStateRoot: hubRoot,
		StateDir: f.root, RunDir: f.t.TempDir(), Spawner: &HubSpawner{EvenerBinary: currentExecutable()},
	})
}

func mixedInstalledHub(t *testing.T, root, glob string) *WebServer {
	t.Helper()
	if err := os.Symlink("../share/evener/bin/evener", "bin/evener"); err != nil {
		t.Fatal(err)
	}
	if err := runMain([]string{"--help"}, io.Discard, defaultMainDeps()); err != nil {
		t.Fatal(err)
	}
	testswap.Swap(t, &buildinfo.Channel, "release")
	testswap.Swap(t, &buildinfo.GitSHA, "abc1234")
	testswap.Swap(t, &buildinfo.GitDirty, "false")
	runDir, err := rendezvous.DefaultDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := rendezvous.EnsureDir(runDir); err != nil {
		t.Fatal(err)
	}
	locks, err := hubcore.NewPersistentResumeLocks(root)
	if err != nil {
		t.Fatal(err)
	}
	deletions, err := hubcore.NewDeletionStore(root)
	if err != nil {
		t.Fatal(err)
	}
	return &WebServer{cfg: hubcore.WebConfig{
		HubStateRoot: root, RunDir: runDir, Past: newRebuiltPastIndex(t, glob),
		Roster: hubcore.NewRoster(runDir, &hubcore.StatusProber{}), ResumeLocks: locks, DeletionStore: deletions,
		Spawner: &HubSpawner{EvenerBinary: resolveEvenerBinaryPath("", currentExecutable(), exec.LookPath), RunDir: runDir},
	}}
}

func TestTranscriptCatchupPastIndex(t *testing.T) {
	legacyHandleTestDir(t)
	f := newTranscriptCatchupStore(t)
	dir, id := f.bucket(transcriptFamilyProjectA), identifier.MustNewSessionID()
	f.idle(dir, id, schema.SessionMeta{})
	indexPastTranscriptForTest(t, dir, id)
	web := f.web()
	entries, _ := web.cfg.Past.Installed()
	worker := transcriptCatchup{families: newTranscriptFamilyLookup(entries)}
	defer worker.close()
	prepareTranscriptFamilyLookup(t, worker.families, 100)
	path := pastTranscriptPath(entries[0])
	defer pastTranscriptIndexes.Forget(path)

	// An admission conflict proves we passed the handle check, without
	// relying on an installed binary or running a host process census.
	drop, err := schema.TryPublishTranscript(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	defer drop()
	attempt := func(want error) {
		t.Helper()
		published, err := worker.archive(t.Context(), web, entries[0], time.Now(), new(transcript.IdleBatch))
		if published || !errors.Is(err, want) {
			t.Fatalf("published=%v err=%v, want false, %v", published, err, want)
		}
	}
	if err := withPastServingView(t.Context(), entries[0], func(pastTranscriptView, string) error {
		if runtime.GOOS == "darwin" {
			attempt(nil) // APFS also defers for active readers.
		} else {
			attempt(schema.ErrTranscriptBusy)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Linux permits concurrent readers, so verify the actual descriptor.
	checkReader := func(want bool) {
		t.Helper()
		if runtime.GOOS != "linux" {
			return
		}
		const fdDir = "/proc/self/fd"
		fds, err := os.ReadDir(fdDir)
		if err != nil {
			t.Fatal(err)
		}
		open := false
		for _, fd := range fds {
			if target, _ := os.Readlink(filepath.Join(fdDir, fd.Name())); target == path {
				open = true
				break
			}
		}
		if open != want {
			t.Fatalf("history reader open=%v, want %v", open, want)
		}
	}
	checkReader(true)
	attempt(schema.ErrTranscriptBusy)
	checkReader(false)
}

func testTranscriptCatchupMissingMetadataLock(t *testing.T) {
	legacyHandleTestDir(t)
	f := newTranscriptCatchupStore(t)
	dir, id := f.bucket(transcriptFamilyProjectA), identifier.MustNewSessionID()
	plain := f.idle(dir, id, schema.SessionMeta{})
	lock := filepath.Join(schema.SessionsDir(dir), id+schema.SessionMetaLockSuffix)
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	web := f.web()
	entries, _ := web.cfg.Past.Installed()
	worker := transcriptCatchup{families: newTranscriptFamilyLookup(entries)}
	defer worker.close()
	prepareTranscriptFamilyLookup(t, worker.families, 100)
	attempt := func() (bool, error) {
		return worker.archive(t.Context(), web, entries[0], time.Now(), new(transcript.IdleBatch))
	}
	deferWithoutRepair := func() {
		t.Helper()
		if published, err := attempt(); published || transcriptAttemptError(err) != nil {
			t.Fatalf("published=%v err=%v", published, err)
		}
		if _, err := os.Lstat(lock); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected lock: %v", err)
		}
	}
	meta := schema.SessionMetaPath(dir, id)
	if err := os.Rename(meta, meta+".saved"); err != nil {
		t.Fatal(err)
	}
	deferWithoutRepair()
	if err := os.Rename(meta+".saved", meta); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(schema.SessionsDir(dir), id+schema.SessionMetaTombstoneSuffix)
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	deferWithoutRepair()
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	release, _, err := schema.AdmitTranscript(t.Context(), dir, id)
	if err != nil {
		t.Fatal(err)
	}
	deferWithoutRepair()
	release()
	if published, err := attempt(); err != nil || !published {
		t.Fatalf("published=%v err=%v", published, err)
	}
	assertLogicalHistory(t, pastTranscriptPath(entries[0]), plain)
}

func assertLogicalHistory(t *testing.T, path string, plain []byte) {
	t.Helper()
	h, err := transcript.OpenHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	logical, err := io.ReadAll(h)
	if err := errors.Join(err, h.Close()); err != nil || !bytes.Equal(logical, plain) {
		t.Fatalf("logical bytes changed: %v", err)
	}
}

func TestTranscriptCatchupSourceMetadata(t *testing.T) {
	f := newTranscriptCatchupStore(t)
	dir, id := f.bucket(transcriptFamilyProjectA), identifier.MustNewSessionID()
	f.idle(dir, id, schema.SessionMeta{})
	path := schema.SessionTranscriptPath(dir, id)
	if err := os.Chmod(path, 0o600|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	var codec transcript.IdleBatch
	published, refusal := codec.ArchiveIdle(t.Context(), path, id, time.Now(), func(publish func() error) error { return publish() })
	if published || !errors.Is(refusal, errors.ErrUnsupported) {
		t.Fatalf("transcript with sticky bit: published=%v err=%v", published, refusal)
	}
	if err := transcriptAttemptError(errors.Join(refusal, schema.ErrTranscriptBusy)); err != nil {
		t.Errorf("joined local refusals deferred catch-up: %v", err)
	}
	if err := transcriptAttemptError(refusal); err != nil {
		t.Errorf("one ineligible transcript deferred catch-up: %v", err)
	}
	if err := transcriptAttemptError(errors.ErrUnsupported); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("lost unsupported filesystem operation: %v", err)
	}
	for _, failure := range []error{unix.ENOTSUP, unix.EIO, unix.ENOSPC, unix.EDQUOT, unix.EROFS} {
		joined := &os.PathError{Op: "archive", Path: path, Err: errors.Join(refusal, schema.ErrTranscriptBusy, failure)}
		if err := transcriptAttemptError(joined); !errors.Is(err, failure) {
			t.Errorf("lost %v in joined error: %v", failure, err)
		}
	}
}

func TestTranscriptCatchupUninstalled(t *testing.T) {
	f := newTranscriptCatchupStore(t)
	dir, id := f.bucket(transcriptFamilyProjectA), identifier.MustNewSessionID()
	f.idle(dir, id, schema.SessionMeta{})
	web := f.web()
	var worker transcriptCatchup
	defer worker.close()
	before := snapshotTranscriptFamilyTree(t, f.root)
	batch, err := worker.step(t.Context(), web)
	if err != nil || batch != (transcriptBatch{}) {
		t.Fatalf("uninstalled worker: %+v %v", batch, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := worker.step(ctx, web); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled worker: %v", err)
	}
	requireTranscriptFamilyTreeUnchanged(t, before, f.root)
}

// Run the installed test binary inside a disposable user and process namespace.
// A normal unit test must not inspect the workstation's running commands.
func TestTranscriptCatchupInstalled(t *testing.T) {
	if flag.Arg(0) != "transcript-catchup" {
		t.Skip("requires isolated process namespace and private install")
	}
	if err := runMain([]string{"--help"}, io.Discard, defaultMainDeps()); err != nil {
		t.Fatal(err)
	}
	testswap.Swap(t, &buildinfo.Channel, "release")
	testswap.Swap(t, &buildinfo.GitSHA, "abc1234")
	testswap.Swap(t, &buildinfo.GitDirty, "false")
	f := newTranscriptCatchupStore(t)
	a, b := f.bucket(transcriptFamilyProjectA), f.bucket(transcriptFamilyProjectB)
	ids := sortedTranscriptIDs(t, 5)
	contents := make(map[string][]byte)
	for i, id := range ids {
		dir := a
		meta := schema.SessionMeta{}
		if i >= 3 {
			dir = b
		}
		if i == 3 {
			meta.IsSubagent, meta.ParentSessionID, meta.JobTreeRootSessionID = true, ids[0], ids[0]
		}
		contents[schema.SessionTranscriptPath(dir, id)] = f.idle(dir, id, meta)
	}
	f.journal(a, ids[0], transcriptFamilyDelegateFixture{DelegateID: "worker", ChildID: ids[3]})
	f.longJournal(b, identifier.MustNewSessionID(), identifier.MustNewSessionID())
	hubRoot := testfs.CanonicalTempDir(t)
	web := f.webAt(hubRoot)
	if !transcriptInstallReady(web) {
		t.Fatal("missing managed installation evidence")
	}
	_, gen := web.cfg.Past.Installed()
	admit, _, err := schema.AdmitTranscript(t.Context(), a, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if admit != nil {
			admit()
		}
	}()
	meta, err := os.Open(filepath.Join(schema.SessionsDir(a), ids[1]+schema.SessionMetaLockSuffix))
	if err != nil {
		t.Fatal(err)
	}
	defer meta.Close()
	if err := unix.Flock(int(meta.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	var worker transcriptCatchup
	defer worker.close()
	pass := func(archived ...int) {
		t.Helper()
		want := map[string]bool{}
		for _, i := range archived {
			dir := a
			if i >= 3 {
				dir = b
			}
			want[schema.SessionTranscriptPath(dir, ids[i])] = true
		}
		for wake := range 8 {
			batch, err := worker.step(t.Context(), web)
			if err != nil || batch.attempted > 2 || batch.inspected > 128 {
				t.Fatalf("wake %d: %+v %v", wake, batch, err)
			}
			t.Logf("wake %d: %+v", wake, batch)
			if batch.wrapped {
				break
			}
			if wake == 7 {
				t.Fatal("did not wrap the installed catalog")
			}
		}
		if _, now := web.cfg.Past.Installed(); now != gen {
			t.Fatalf("maintenance changed generation %d to %d", gen, now)
		}
		for path, plain := range contents {
			raw, err := os.ReadFile(path)
			if err != nil || (len(raw) < len(plain)) != want[path] {
				t.Fatalf("%s: %d -> %d, want archived=%v: %v", path, len(plain), len(raw), want[path], err)
			}
			assertLogicalHistory(t, path, plain)
		}
	}
	pass(2, 4)
	if _, err := os.Stat(filepath.Join(hubRoot, "transcript-catchup.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(f.root, "transcript-catchup.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cursor at default root: %v", err)
	}
	if err := unix.Flock(int(meta.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	pass(1, 2, 4)
	admit()
	admit = nil
	pass(0, 1, 2, 3, 4)
	worker.close()
	worker = transcriptCatchup{}
	batch, err := worker.step(t.Context(), web)
	if err != nil || batch.inspected != 5 || batch.attempted != 0 || !batch.wrapped {
		t.Fatalf("restart: %+v %v", batch, err)
	}
	t.Run("missing metadata lock", testTranscriptCatchupMissingMetadataLock)
	t.Run("oversized record", testTranscriptCatchupOversizedRecord)
	t.Run("retained family", func(t *testing.T) { checkTranscriptFamilyAfterDeletion(t, true) })
	t.Run("timer", func(t *testing.T) { synctest.Test(t, testTranscriptCatchupTimer) })
	t.Run("sidecars", func(t *testing.T) { testTranscriptCatchupSidecars(t, false) })
	t.Run("abandoned stages", func(t *testing.T) { testTranscriptCatchupSidecars(t, true) })
}

func testTranscriptCatchupOversizedRecord(t *testing.T) {
	f := newTranscriptCatchupStore(t)
	dir := f.bucket(transcriptFamilyProjectA)
	ids := sortedTranscriptIDs(t, 3)
	plain := [][]byte{
		f.idleWithText(dir, ids[0], schema.SessionMeta{}, strings.Repeat("x", 8<<20)),
		f.idle(dir, ids[1], schema.SessionMeta{}),
		f.idle(dir, ids[2], schema.SessionMeta{}),
	}
	_, record, _ := bytes.Cut(plain[0], []byte{'\n'})
	if len(record)-1 <= 8<<20 || len(plain[0]) >= 64<<20 {
		t.Fatalf("fixture record=%d bytes, transcript=%d bytes", len(record)-1, len(plain[0]))
	}
	if scanned, err := transcript.Scan(t.Context(), bytes.NewReader(plain[0]), 16<<20, nil); err != nil || scanned.TornTail {
		t.Fatalf("invalid fixture: torn tail=%v, err=%v", scanned.TornTail, err)
	}
	web := f.web()
	var worker transcriptCatchup
	defer worker.close()
	check := func(archived int) {
		t.Helper()
		for i, id := range ids {
			path := schema.SessionTranscriptPath(dir, id)
			raw := fileBytes(t, path)
			if i > archived {
				if !bytes.Equal(raw, plain[i]) {
					t.Fatalf("plain history %d changed", i)
				}
				continue
			}
			if len(raw) >= len(plain[i]) {
				t.Fatalf("history %d physical size=%d, want under %d", i, len(raw), len(plain[i]))
			}
			h, err := transcript.OpenHistory(path)
			if err != nil {
				t.Fatal(err)
			}
			logical, err := io.ReadAll(h)
			if err := errors.Join(err, h.Close()); err != nil || !bytes.Equal(logical, plain[i]) {
				t.Fatalf("logical history %d changed: %v", i, err)
			}
		}
	}
	batch, err := worker.step(t.Context(), web)
	if want := (transcriptBatch{inspected: 2, attempted: 2, archived: 2}); err != nil || batch != want {
		t.Fatalf("first wake: batch=%+v err=%v (line too long=%t), want %+v and no backoff", batch, err, errors.Is(err, transcript.ErrLineTooLong), want)
	}
	check(1)
	worker.close()
	worker = transcriptCatchup{}
	batch, err = worker.step(t.Context(), web)
	if want := (transcriptBatch{inspected: 1, attempted: 1, archived: 1, wrapped: true}); err != nil || batch != want {
		t.Fatalf("wake from saved cursor: batch=%+v err=%v, want %+v", batch, err, want)
	}
	check(2)
}

func testTranscriptCatchupSidecars(t *testing.T, recoverStages bool) {
	synctest.Test(t, func(t *testing.T) {
		f := newTranscriptCatchupStore(t)
		dir := f.bucket(transcriptFamilyProjectA)
		plain := make(map[string][]byte)
		for _, id := range sortedTranscriptIDs(t, 3) {
			plain[schema.SessionTranscriptPath(dir, id)] = f.idle(dir, id, schema.SessionMeta{})
		}
		for range 512 {
			id := identifier.MustNewSessionID()
			path := schema.SessionAPILogPath(dir, id)
			if recoverStages {
				path = filepath.Join(schema.SessionsDir(dir), "."+id+schema.SessionTranscriptSuffix+".idle-stage")
			}
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		web := f.web()
		if !recoverStages {
			var worker transcriptCatchup
			defer worker.close()
			before := snapshotTranscriptFamilyTree(t, f.root)
			batch, err := worker.step(t.Context(), web)
			if err != nil || !batch.preparing {
				t.Fatalf("initial slice: %+v %v", batch, err)
			}
			// A launch-target change during read-only work must be detected
			// before the first attempt or cursor write, even in the same wake.
			spawner := web.cfg.Spawner.(*HubSpawner)
			binary := spawner.EvenerBinary
			spawner.EvenerBinary = filepath.Join(f.root, "uninstalled")
			slices := 0
			for ; slices < 8; slices++ {
				batch, err = worker.step(t.Context(), web)
				if err != nil || batch != (transcriptBatch{preparing: true}) {
					break
				}
			}
			if err != nil || slices == 0 || batch != (transcriptBatch{}) {
				t.Fatalf("changed installation after %d read-only slices: %+v %v", slices, batch, err)
			}
			requireTranscriptFamilyTreeUnchanged(t, before, f.root)
			spawner.EvenerBinary = binary
		}
		log, err := os.CreateTemp(t.TempDir(), "catchup")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = log.Close() })
		testswap.Swap(t, &os.Stderr, log)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go runTranscriptCatchup(ctx, web)
		time.Sleep(time.Minute - time.Nanosecond)
		synctest.Wait()
		cancel()
		synctest.Wait()
		archived := 0
		for path, original := range plain {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if info.Size() < int64(len(original)) {
				archived++
			}
		}
		want := 2
		if recoverStages {
			want = 0
			stages, err := filepath.Glob(filepath.Join(schema.SessionsDir(dir), ".*.idle-stage"))
			if err != nil || len(stages) != 511 {
				t.Fatalf("remaining stages=%d, want 511: %v", len(stages), err)
			}
		}
		if archived != want {
			t.Fatalf("archived %d histories before the first minute, want %d", archived, want)
		}
	})
}

func testTranscriptCatchupTimer(t *testing.T) {
	f := newTranscriptCatchupStore(t)
	dir := f.bucket(transcriptFamilyProjectA)
	ids := sortedTranscriptIDs(t, 3)
	plain := make(map[string][]byte)
	for _, id := range ids {
		plain[id] = f.idle(dir, id, schema.SessionMeta{})
	}
	web := f.web()
	cursor := filepath.Join(f.root, "transcript-catchup.json")
	if err := os.Mkdir(cursor, 0o700); err != nil {
		t.Fatal(err)
	}
	log, err := os.CreateTemp(t.TempDir(), "catchup")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = log.Close() })
	testswap.Swap(t, &os.Stderr, log)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		runTranscriptCatchup(ctx, web)
	}()
	check := func(want int) {
		t.Helper()
		synctest.Wait()
		for i, id := range ids {
			data, err := os.ReadFile(schema.SessionTranscriptPath(dir, id))
			if err != nil || (len(data) < len(plain[id])) != (i < want) {
				t.Fatalf("history %d: want %d archived, got size %d, err %v", i, want, len(data), err)
			}
		}
	}
	check(0)
	if err := os.Remove(cursor); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2*time.Minute - time.Nanosecond)
	check(0)
	time.Sleep(time.Nanosecond)
	check(2)
	time.Sleep(time.Minute - time.Nanosecond)
	check(2)
	time.Sleep(time.Nanosecond)
	check(3)
	cancel()
	synctest.Wait()
	select {
	case <-stopped:
	default:
		t.Fatal("worker did not join on cancellation")
	}
	data, err := os.ReadFile(log.Name())
	if err != nil || bytes.Count(data, []byte("\n")) < 2 || bytes.Contains(data, []byte(f.root)) || bytes.Contains(data, []byte(ids[0])) {
		t.Fatalf("expected private failure and progress diagnostics (%d bytes, err %v)", len(data), err)
	}
}
