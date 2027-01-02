//go:build linux || darwin

package transcript

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/spf13/afero"
	"golang.org/x/sys/unix"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/internal/archivefixture"
	"primeradiant.com/evener/fuzz/fault"
	"primeradiant.com/evener/identifier"
)

// A concurrent fork holds the same open file descriptions until exec closes
// the child's copies. Keep just this fixture's copies alive across release.
func keepForkCopies(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	want := info.Sys().(*syscall.Stat_t)
	fds, err := os.ReadDir("/dev/fd")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, entry := range fds {
		fd, err := strconv.Atoi(entry.Name())
		var st syscall.Stat_t
		if err != nil || syscall.Fstat(fd, &st) != nil || st.Dev != want.Dev || st.Ino != want.Ino {
			continue
		}
		dup, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = unix.Close(dup) })
		found = true
	}
	if !found {
		t.Fatalf("no open descriptor for %s", path)
	}
}

func TestIdleRemovalAfterWriterClose(t *testing.T) {
	t.Parallel()
	w, path := newRecordWriter(t)
	keepForkCopies(t, path)
	if release, err := GuardRemoval(path); !errors.Is(err, syscall.EWOULDBLOCK) {
		if release != nil {
			release()
		}
		t.Fatalf("sweep over live writer: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	release, err := GuardRemoval(path)
	if err != nil {
		t.Fatalf("sweep after close: %v", err)
	}
	release()
	next, err := OpenWriter(path)
	if err != nil {
		t.Fatalf("resume after close: %v", err)
	}
	if err := next.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestIdleCreationDuringRemoval(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "history")
	stage := filepath.Join(dir, ".history.idle-stage")
	if err := os.WriteFile(stage, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	release, err := GuardRemoval(path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := os.Lstat(stage); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("abandoned stage: %v", err)
	}
	if w, err := NewWriter(path, sharedFileHeader); !errors.Is(err, syscall.EWOULDBLOCK) {
		if w != nil {
			_ = w.Close()
		}
		t.Fatalf("created during sweep: %v", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("path became visible: %v", err)
	}
	keepForkCopies(t, filepath.Join(dir, ".history.history-lock"))
	release()
	w, err := NewWriter(path, sharedFileHeader)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestIdleRemovalUnderAdmission(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.Mkdir(schema.SessionsDir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	id := sharedFileHeader.SessionID
	path := schema.SessionTranscriptPath(dir, id)
	admitted, _, err := schema.AdmitTranscript(t.Context(), dir, id)
	if err != nil {
		t.Fatal(err)
	}
	defer admitted()
	release, err := GuardRemoval(path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if w, err := NewWriter(path, sharedFileHeader); !errors.Is(err, syscall.EWOULDBLOCK) {
		if w != nil {
			_ = w.Close()
		}
		t.Fatalf("creation during deletion: %v", err)
	}
	sibling := sharedFileHeader
	sibling.SessionID = identifier.MustNewSessionID()
	w, err := NewWriter(schema.SessionTranscriptPath(dir, sibling.SessionID), sibling)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	release()
	if publish, err := schema.TryPublishTranscript(dir, id); !errors.Is(err, schema.ErrTranscriptBusy) {
		if publish != nil {
			publish()
		}
		t.Fatalf("sweep released admission: %v", err)
	}
	keepForkCopies(t, filepath.Join(schema.SessionsDir(dir), "."+id+".history-lock"))
	admitted()
	// The offline upgrader must also be able to guard the destination.
	publish, err := schema.TryPublishTranscript(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	defer publish()
	done, err := GuardRemoval(path)
	if err != nil {
		t.Fatal(err)
	}
	done()
}

func TestIdlePublicationReleasesMetadata(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.Mkdir(schema.SessionsDir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	id := sharedFileHeader.SessionID
	path := filepath.Join(schema.SessionsDir(dir), id+schema.SessionMetaLockSuffix)
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		ok, err := schema.TryWithSessionMetaWriteLock(dir, id, func() error {
			keepForkCopies(t, path)
			return nil
		})
		if !ok || err != nil {
			t.Fatalf("metadata acquisition: %v, %v", ok, err)
		}
	}
}

func TestIdleForkPublication(t *testing.T) {
	w, path := newRecordWriter(t)
	defer w.Close()
	busy := func() {
		t.Helper()
		if release, err := GuardRemoval(path); !errors.Is(err, syscall.EWOULDBLOCK) {
			if release != nil {
				release()
			}
			t.Fatalf("sweep over writer: %v", err)
		}
	}
	busy()
	created, done, err := HoldForPublication(path)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	r := idleRecord(t, w, "first")
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	busy()
	keepForkCopies(t, path)
	done()
	release, err := GuardRemoval(path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if now, err := os.Stat(path); err != nil || !os.SameFile(created, now) {
		t.Fatalf("fork identity: %v", err)
	}
	id := sharedFileHeader.SessionID
	if err := CheckForkOutput(path, id, r.Length); err != nil {
		t.Fatal(err)
	}
	if CheckForkOutput(path, id, 0) == nil || CheckForkOutput(path, id+"2", r.Length) == nil {
		t.Fatal("rollback accepted another writer's output")
	}
}

func TestIdleRemovalReleasesBody(t *testing.T) {
	t.Parallel()
	path := newSharedFileTranscript(t)
	release, err := GuardRemoval(path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	keepForkCopies(t, path)
	release()
	guard, err := GuardRemoval(path)
	if err != nil {
		t.Fatalf("second sweep: %v", err)
	}
	guard()
}

func TestIdleRemovalDuringStaging(t *testing.T) {
	path := newSharedFileTranscript(t)
	stage := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".idle-stage")
	f, err := os.OpenFile(stage, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	release, err := GuardRemoval(path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(stage); err != nil {
		t.Fatalf("swept a live stage: %v", err)
	}
}

func openReapSessions(t *testing.T) *os.File {
	t.Helper()
	path := schema.SessionsDir(t.TempDir())
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dir.Close() })
	return dir
}

func TestReapIdleStage(t *testing.T) {
	t.Parallel()
	dir := openReapSessions(t)
	id := identifier.MustNewSessionID()
	path := filepath.Join(dir.Name(), id+schema.SessionTranscriptSuffix)
	header := sharedFileHeader
	header.SessionID = id
	w, err := NewWriter(path, header)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	for _, stage := range []string{idleStagePath(path), restoreStagePath(path)} {
		f, err := os.OpenFile(stage, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatal(err)
		}
		for _, live := range []bool{true, false} {
			if !live {
				keepForkCopies(t, stage)
				if err := lockTranscript(f, unix.LOCK_UN); err != nil {
					t.Fatal(err)
				}
				if err := f.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if tried, err := ReapIdleStage(dir, filepath.Base(stage)); err != nil || !tried {
				t.Fatalf("reap %q, live=%t: tried=%t, err=%v", stage, live, tried, err)
			}
			if _, err := os.Lstat(stage); live && err != nil || !live && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("stage %q, live=%t: %v", stage, live, err)
			}
		}
	}
	idleRecord(t, w, "after cleanup")
}

func TestReapIdleStageYieldsToDeletion(t *testing.T) {
	t.Parallel()
	dir := openReapSessions(t)
	root, id := filepath.Dir(dir.Name()), identifier.MustNewSessionID()
	path := schema.SessionTranscriptPath(root, id)
	stage := restoreStagePath(path)
	for _, p := range []string{path, stage} {
		if err := os.WriteFile(p, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	admitted, _, err := schema.AdmitTranscript(t.Context(), root, id)
	if err != nil {
		t.Fatal(err)
	}
	defer admitted()
	if tried, err := ReapIdleStage(dir, filepath.Base(stage)); !tried || err != nil {
		t.Fatalf("reap while admitted: tried=%t, err=%v", tried, err)
	}
	if _, err := os.Stat(stage); err != nil {
		t.Fatalf("maintenance entered during deletion: %v", err)
	}
	release, err := GuardRemoval(path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := os.Stat(stage); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stage after deletion guard: %v", err)
	}
}

func TestReapIdleStageRestoreCreating(t *testing.T) {
	t.Parallel()
	dir := openReapSessions(t)
	path := filepath.Join(dir.Name(), identifier.MustNewSessionID()+schema.SessionTranscriptSuffix)
	source, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	if err := syscall.Flock(int(source.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	// A foreground restore is exclusive on its source before creating the
	// stage. Its new descriptor cannot yet hold the stage lock at O_EXCL.
	stage, err := os.OpenFile(restoreStagePath(path), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Close()
	if tried, err := ReapIdleStage(dir, filepath.Base(stage.Name())); !tried || err != nil {
		t.Fatalf("restore in progress: tried=%t, err=%v", tried, err)
	}
	if _, err := currentTranscriptFile(stage); err != nil {
		t.Fatal(err)
	}
}

func TestReapIdleStageRefusesAmbiguousFiles(t *testing.T) {
	t.Parallel()
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	stage := func() string {
		return idleStagePath(filepath.Join(dir.Name(), identifier.MustNewSessionID()+schema.SessionTranscriptSuffix))
	}
	foreign := filepath.Join(dir.Name(), "foreign")
	if err := os.WriteFile(foreign, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, create := range []func(string) error{
		func(path string) error { return os.Symlink(foreign, path) },
		func(path string) error { return os.Link(foreign, path) },
		func(path string) error { return syscall.Mkfifo(path, 0600) },
		func(path string) error { return os.Mkdir(path, 0700) },
		func(path string) error { return os.WriteFile(path, nil, os.ModeSticky|0600) },
	} {
		path := stage()
		if err := create(path); err != nil {
			t.Fatal(err)
		}
		if tried, err := ReapIdleStage(dir, filepath.Base(path)); err != nil || !tried {
			t.Fatalf("ambiguous stage: tried=%t, err=%v", tried, err)
		}
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("ambiguous stage %q: %v", path, err)
		}
	}
	for _, name := range []string{".bad.transcript.jsonl.idle-stage", filepath.Base(stage()) + ".bak", "../" + filepath.Base(stage()), "foreign"} {
		if tried, err := ReapIdleStage(dir, name); err != nil || tried {
			t.Fatalf("unrelated name %q: tried=%t, err=%v", name, tried, err)
		}
	}
}

func TestReapIdleStageDirectoryReplaced(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, schema.SessionsSubdir)
	name := idleStagePath(identifier.MustNewSessionID() + schema.SessionTranscriptSuffix)
	create := func() {
		t.Helper()
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	create()
	dir, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	moved := filepath.Join(root, "moved")
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	create()
	if tried, err := ReapIdleStage(dir, name); err != nil || !tried {
		t.Fatalf("stale stage: tried=%t, err=%v", tried, err)
	}
	for _, parent := range []string{path, moved} {
		if _, err := os.Lstat(filepath.Join(parent, name)); err != nil {
			t.Fatal(err)
		}
	}
}

func idleProcessFixture(t *testing.T) (string, []byte) {
	t.Helper()
	w, path := newRecordWriter(t)
	idleRecord(t, w, strings.Repeat("a", 128<<10))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	ageIdleFile(t, path)
	return path, idleBytes(t, path)
}

func ageIdleFile(t *testing.T, path string) {
	t.Helper()
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

func idleStat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func idleLogicalBytes(t *testing.T, path string) []byte {
	t.Helper()
	h, err := OpenHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	data, err := io.ReadAll(h)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestIdleRestoreStageVerification(t *testing.T) {
	_, history := idleProcessFixture(t)
	header, record, _ := bytes.Cut(history, []byte{'\n'})
	plain := bytes.Repeat([]byte{'\n'}, 2*archiveFrameSize+137)
	copy(plain, header)
	copy(plain[archiveFrameSize:], record)
	body := archivefixture.Encode(t, plain)
	a, err := readArchive(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	dst := writeTestArchiveFile(t, plain)
	scratch := make([]byte, archiveFrameSize)
	verify := func() error {
		return verifyIdleStage(t.Context(), dst.Name(), idleStat(t, dst.Name()), nil, a.frames, &IdleBatch{size: a.size, block: scratch})
	}
	if err := verify(); err != nil {
		t.Fatal(err)
	}
	write := func(data []byte, off int) {
		t.Helper()
		if _, err := dst.WriteAt(data, int64(off)); err != nil {
			t.Fatal(err)
		}
	}
	last := len(plain) - 1
	write([]byte{plain[last] ^ 1}, last)
	if err := verify(); !errors.Is(err, ErrArchiveRead) {
		t.Fatalf("damaged short frame: %v", err)
	}
	write(plain[last:], last)
	write(plain[archiveFrameSize:2*archiveFrameSize], 0)
	write(plain[:archiveFrameSize], archiveFrameSize)
	if err := verify(); !errors.Is(err, ErrArchiveRead) {
		t.Fatalf("reordered frames: %v", err)
	}
}

func seedArchive(t *testing.T, path string) {
	t.Helper()
	archivefixture.Replace(t, path, idleBytes(t, path))
}
func TestIdleRestoreOffsets(t *testing.T) {
	for _, tc := range []struct {
		name    string
		archive func(*testing.T, string)
	}{
		{"independent fixture", seedArchive},
		{"publication", func(t *testing.T, path string) { requireIdleConversion(t, path, true) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, plain := idleProcessFixture(t)
			before := idleStat(t, path)
			tc.archive(t, path)
			cold := idleStat(t, path)
			if cold.Size() >= before.Size() || !cold.ModTime().Equal(before.ModTime()) || !bytes.Equal(idleLogicalBytes(t, path), plain) {
				t.Fatalf("archive: %d -> %d", before.Size(), cold.Size())
			}
			requireIdleConversion(t, path, false)
			if !os.SameFile(cold, idleStat(t, path)) {
				t.Fatal("replaced a settled archive")
			}
			w, _, ranges, err := openWriter(path, sharedFileHeader.SessionID, true, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			if len(ranges) != 1 || ranges[0].Offset+ranges[0].Length != int64(len(plain)) || !bytes.Equal(idleBytes(t, path), plain) {
				t.Fatal("wrong restored range or contents")
			}
			if idleRecord(t, w, "late").Offset != int64(len(plain)) {
				t.Fatal("lost append boundary")
			}
		})
	}
}
func publishIdle(fn func() error) error { return fn() }

func TestIdleBatchIndependentHistories(t *testing.T) {
	for _, sizes := range [][2]int{{32 << 10, archiveFrameSize + 137}, {archiveFrameSize + 137, 32 << 10}} {
		var batch IdleBatch
		for i, size := range sizes {
			w, path := newRecordWriter(t)
			idleRecord(t, w, strings.Repeat([]string{"a", "b"}[i], size))
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			ageIdleFile(t, path)
			plain := idleBytes(t, path)
			admit := publishIdle
			if i == 0 {
				admit = func(func() error) error {
					if !bytes.Equal(idleLogicalBytes(t, idleStagePath(path)), plain) {
						t.Fatal("incorrect stage before refusal")
					}
					return os.ErrPermission
				}
			}
			changed, err := batch.ArchiveIdle(t.Context(), path, sharedFileHeader.SessionID, time.Now(), admit)
			if i == 0 {
				if changed || !errors.Is(err, os.ErrPermission) || !bytes.Equal(idleBytes(t, path), plain) {
					t.Fatalf("refused %d bytes: published=%t err=%v", size, changed, err)
				}
			} else if !changed || err != nil || !bytes.Equal(idleLogicalBytes(t, path), plain) {
				t.Fatalf("next %d bytes: published=%t err=%v", size, changed, err)
			}
		}
	}
}

func TestIdleCandidateSkipsRecentWithoutOpening(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires file permissions to deny open")
	}
	path, _ := idleProcessFixture(t)
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	modified := idleStat(t, path).ModTime()
	if ok, err := IdleCandidate(path, modified); ok || err != nil {
		t.Fatalf("too recent: candidate=%t err=%v", ok, err)
	}
	if ok, err := IdleCandidate(path, modified.Add(time.Nanosecond)); ok || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("old enough: candidate=%t err=%v", ok, err)
	}
}

func TestIdleCandidate(t *testing.T) {
	path, plain := idleProcessFixture(t)
	check := func(before time.Time, want bool) {
		t.Helper()
		got, err := IdleCandidate(path, before)
		if err != nil || got != want {
			t.Fatalf("candidate = %v, want %v: %v", got, want, err)
		}
	}
	cutoff := time.Now().Add(-time.Hour)
	check(idleStat(t, path).ModTime(), false)
	check(cutoff, true)
	if err := os.Link(path, path+".link"); err != nil {
		t.Fatal(err)
	}
	check(cutoff, false)
	if err := os.Remove(path + ".link"); err != nil {
		t.Fatal(err)
	}
	requireIdleConversion(t, path, true)
	check(cutoff, false)
	if !bytes.Equal(idleLogicalBytes(t, path), plain) {
		t.Fatal("inspection changed history")
	}
	path, plain = idleProcessFixture(t)
	if err := os.Truncate(path, int64(len(plain))-1); err != nil {
		t.Fatal(err)
	}
	ageIdleFile(t, path)
	check(cutoff, false)
	header, _, _ := bytes.Cut(plain, []byte{'\n'})
	if err := os.Truncate(path, int64(len(header)+1)); err != nil {
		t.Fatal(err)
	}
	ageIdleFile(t, path)
	check(cutoff, true)
	before := idleAllocated(t, path)
	requireIdleConversion(t, path, true)
	check(cutoff, false)
	if idleAllocated(t, path) > before || !bytes.Equal(idleLogicalBytes(t, path), plain[:len(header)+1]) {
		t.Fatal("archiving grew the allocation or changed the header-only history")
	}
}

func TestIdleRejectsLargerAllocation(t *testing.T) {
	// Exercise replacement directly: an incompressible block plus the archive
	// table needs another block, unlike ordinary JSON histories.
	path, _ := idleProcessFixture(t)
	plain := make([]byte, 16<<10)
	_, _ = rand.NewChaCha8([32]byte{}).Read(plain)
	if err := os.WriteFile(path, plain, 0600); err != nil {
		t.Fatal(err)
	}
	f, err := openTranscriptAppendFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	before := idleStat(t, path)
	digest := sha256.Sum256(plain)
	changed, err := replaceIdle(t.Context(), f, before, nil, digest[:], publishIdle, newArchiveScratch(before.Size()))
	if err != nil || changed || !os.SameFile(before, idleStat(t, path)) || !bytes.Equal(idleBytes(t, path), plain) {
		t.Fatalf("larger archive: published=%t err=%v", changed, err)
	}
}

func TestIdleStageVerification(t *testing.T) {
	path, plain := idleProcessFixture(t)
	digest := sha256.Sum256(plain)
	for _, test := range []struct {
		name string
		hash []byte
	}{
		{"plain-instead-of-archive", digest[:]},
		{"decoded-mismatch", make([]byte, sha256.Size)},
	} {
		size := int64(len(plain))
		err := verifyIdleStage(t.Context(), path, idleStat(t, path), test.hash, nil, newArchiveScratch(size))
		if !errors.Is(err, ErrArchiveRead) || errors.Is(err, errArchiveSourceChanged) {
			t.Fatalf("%s: %v", test.name, err)
		}
		if test.name == "plain-instead-of-archive" {
			requireIdleConversion(t, path, true)
		}
	}
}

func requireIdleConversion(t *testing.T, path string, want bool) {
	t.Helper()
	changed, err := new(IdleBatch).ArchiveIdle(t.Context(), path, sharedFileHeader.SessionID, time.Now().Add(-time.Hour), publishIdle)
	if changed != want || err != nil {
		t.Fatalf("converted=%t, want %t: %v", changed, want, err)
	}
}

func TestIdlePublicationHandsOffBothGenerations(t *testing.T) {
	path, _ := idleProcessFixture(t)
	changed, err := new(IdleBatch).ArchiveIdle(t.Context(), path, sharedFileHeader.SessionID, time.Now(), func(publish func() error) error {
		if err := publish(); err != nil {
			return err
		}
		// The first foreground request after admission opens cannot still
		// encounter a publication lock on the new canonical file.
		release, err := GuardRemoval(path)
		if err != nil {
			t.Fatalf("removal after handoff: %v", err)
		}
		release()
		return nil
	})
	if !changed || err != nil {
		t.Fatalf("published=%t: %v", changed, err)
	}
}

func TestIdleForegroundWins(t *testing.T) {
	for op, wantErr := range map[string]error{
		"held": nil, "append": errArchiveSourceChanged, "replace": errArchiveSourceChanged,
		"chmod":  errArchiveSourceChanged,
		"delete": os.ErrNotExist, "damage-stage": ErrArchiveRead, "cancel": context.Canceled,
	} {
		t.Run(op, func(t *testing.T) {
			path, want := idleProcessFixture(t)
			before := idleStat(t, path)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			called := false
			ok, err := new(IdleBatch).ArchiveIdle(ctx, path, sharedFileHeader.SessionID, time.Now(), func(publish func() error) error {
				called = true
				stage := idleStagePath(path)
				if !bytes.Equal(idleLogicalBytes(t, stage), want) {
					t.Fatal("publication admitted before final stage was complete")
				}
				switch op {
				case "held", "append":
					w := openSharedFileWriter(t, path)
					defer w.Close()
					if op == "append" {
						idleRecord(t, w, "late")
						if err := w.Close(); err != nil {
							t.Fatal(err)
						}
						want = idleBytes(t, path)
					}
				case "chmod":
					if err := os.Chmod(path, before.Mode()|os.ModeSticky); err != nil {
						t.Fatal(err)
					}
				case "replace", "damage-stage":
					target := path
					if op == "damage-stage" {
						target = stage
					}
					changed := idleBytes(t, target)
					changed[len(changed)-3] ^= 1
					if err := os.WriteFile(target, changed, 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.Chtimes(target, before.ModTime(), before.ModTime()); err != nil {
						t.Fatal(err)
					}
					if target == path {
						want = changed
					}
				case "delete":
					release, err := GuardRemoval(path)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
					release()
				case "cancel":
					cancel()
				}
				return publish()
			})
			if !called || ok || !errors.Is(err, wantErr) {
				t.Fatalf("admit=%t published=%t err=%v", called, ok, err)
			}
			if op == "delete" {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("history returned after deletion: %v", err)
				}
			} else if !bytes.Equal(want, idleBytes(t, path)) || !os.SameFile(before, idleStat(t, path)) {
				t.Fatal("changed a foreground generation")
			}
			if _, err := os.Lstat(idleStagePath(path)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("stage remains: %v", err)
			}
		})
	}
}

func TestIdleLargeHistory(t *testing.T) {
	path, plain := idleProcessFixture(t)
	header, record, _ := bytes.Cut(plain, []byte{'\n'})
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// Cross the header and entry boundaries separately. Short blank lines
	// carry the history past frame 16 without growing six more giant lines.
	padding := bytes.Repeat([]byte{' '}, 8<<20)
	parts := [][]byte{padding, header, {'\n'}, padding, record}
	filler := bytes.Repeat(append(padding[:4095:4095], '\n'), 2048)
	for range 6 {
		parts = append(parts, filler)
	}
	for _, part := range parts {
		if _, err := f.Write(part); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	ageIdleFile(t, path)
	if ok, err := IdleCandidate(path, time.Now()); !ok || err != nil {
		t.Fatalf("large candidate = %t: %v", ok, err)
	}
	requireIdleConversion(t, path, true)
	w, _, _, err := openWriter(path, sharedFileHeader.SessionID, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	restored, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	buf := make([]byte, len(padding))
	for i, part := range parts {
		got := buf[:len(part)]
		if _, err := io.ReadFull(restored, got); err != nil || !bytes.Equal(got, part) {
			t.Fatalf("restored part %d differs: %v", i, err)
		}
	}
	if n, err := restored.Read(buf); n != 0 || err != io.EOF {
		t.Fatalf("unexpected restored tail: %d bytes, %v", n, err)
	}
}

func TestIdleEligibility(t *testing.T) {
	path, plain := idleProcessFixture(t)
	id := sharedFileHeader.SessionID
	for _, tc := range []struct {
		name   string
		suffix []byte
		want   error
	}{
		{"recent", nil, nil},
		{"torn", bytes.Repeat([]byte{'x'}, 128<<10), nil},
		{"malformed", []byte("x\n"), ErrInvalidRecordBoundary},
		{"large malformed", append(bytes.Repeat([]byte{'x'}, 8<<20+1), '\n'), ErrInvalidRecordBoundary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := slices.Concat(plain, tc.suffix)
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			if tc.name != "recent" {
				ageIdleFile(t, path)
			}
			before := idleStat(t, path)
			changed, err := new(IdleBatch).ArchiveIdle(t.Context(), path, id, time.Now(), func(func() error) error {
				t.Fatal("tried to publish ineligible history")
				return nil
			})
			if changed || !errors.Is(err, tc.want) || !os.SameFile(before, idleStat(t, path)) || before.Size() != idleStat(t, path).Size() {
				t.Fatalf("ineligible history: published=%t err=%v", changed, err)
			}
		})
	}
}

func TestIdleScanPreservesReadError(t *testing.T) {
	src := iotest.DataErrReader(io.MultiReader(strings.NewReader("x"), iotest.ErrReader(syscall.EIO)))
	r := &idleScanReader{ctx: t.Context(), src: src}
	var buf [1]byte
	if _, err := r.Read(buf[:]); !errors.Is(err, syscall.EIO) {
		t.Fatalf("read error: got %v, want %v", err, syscall.EIO)
	}
}

func TestIdleRestoreRetainedRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session", "transcript.jsonl")
	plan := faultPlan(created+2, created+3, created+5)
	w, err := newWriterFS(fault.FS(afero.NewOsFs(), fault.FromBytes(plan)), path, sharedFileHeader, true)
	if err != nil {
		t.Fatal(err)
	}
	r, err := w.Record(steeringTurn(strings.Repeat("r", 128<<10)), RecordOptions{Door: DoorSynced})
	var retained *RetainedUnsyncedError
	if !errors.As(err, &retained) || retained.Seq != 0 || !r.Recorded {
		t.Fatalf("retained record: recorded=%t, %v", r.Recorded, err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	plain := idleBytes(t, path)
	ageIdleFile(t, path)
	seedArchive(t, path)
	w = openSharedFileWriter(t, path)
	idleRecord(t, w, "late")
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	requireLateAppend(t, idleBytes(t, path), plain)
}

func TestIdleRestoreTornFirstWrite(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"record", "commit"} {
		t.Run(kind, func(t *testing.T) {
			restored, prefix := idleProcessFixture(t)
			plain := filepath.Join(t.TempDir(), "plain.jsonl")
			if err := os.WriteFile(plain, prefix, 0600); err != nil {
				t.Fatal(err)
			}
			seedArchive(t, restored)
			late, commit := steeringTurn("late"), commitTurns(0)
			recordLate := func(w *Writer) Record {
				t.Helper()
				r, err := w.Record(late, RecordOptions{Door: DoorSynced})
				if err != nil || !r.Recorded || r.Ordinal != 1 || r.Seq != 1 || r.Offset != int64(len(prefix)) {
					t.Fatalf("next record = %+v, %v", r, err)
				}
				return r
			}
			resume := func(path string, want []byte, count int) *Writer {
				t.Helper()
				w, replay, err := OpenWriterForSession(path, sharedFileHeader.SessionID)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(idleBytes(t, path), want) || len(replay) != count || !reflect.DeepEqual(replay, readSharedFileEntries(t, path)) {
					t.Fatalf("%s: resumed %d entries, want exact replay of %d entries in %d bytes", path, len(replay), count, len(want))
				}
				return w
			}

			paths := []string{plain, restored}
			for _, path := range paths {
				w := openSharedFileWriter(t, path)
				var last Record
				if kind == "commit" {
					w.BeginExecution("turn_m9", false)
					records, err := w.RecordCommit(commit)
					if err != nil || len(records) != len(commit) {
						t.Fatalf("commit: %d records, %v", len(records), err)
					}
					last = records[len(records)-1]
				} else {
					last = recordLate(w)
				}
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				// Cut inside the last line, leaving both markers and the copy intact in a commit.
				if err := os.Truncate(path, last.Offset+last.Length/2); err != nil {
					t.Fatal(err)
				}
			}
			if !bytes.Equal(idleBytes(t, restored), idleBytes(t, plain)) {
				t.Fatal("torn first write differs from plain control")
			}

			for _, path := range paths {
				w := resume(path, prefix, 1)
				next := recordLate(w)
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				synced := idleBytes(t, path)
				if next.Offset+next.Length != int64(len(synced)) {
					t.Fatalf("%s: next record ends at %d, file ends at %d", path, next.Offset+next.Length, len(synced))
				}
				requireLateAppend(t, synced, prefix)
				if err := resume(path, synced, 2).Close(); err != nil {
					t.Fatal(err)
				}
			}
			if !bytes.Equal(idleBytes(t, restored), idleBytes(t, plain)) {
				t.Fatal("restored retry differs from plain control")
			}
		})
	}
}

func TestIdleRestoreDamagedTail(t *testing.T) {
	w, path := newRecordWriter(t)
	idleRecord(t, w, strings.Repeat("a", archiveFrameSize+100))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	ageIdleFile(t, path)
	seedArchive(t, path)
	cold := idleBytes(t, path)
	cold[len(cold)-1] ^= 1
	if err := os.WriteFile(path, cold, 0600); err != nil {
		t.Fatal(err)
	}
	before := idleStat(t, path)
	for range 2 {
		w, _, err := OpenWriterForSession(path, sharedFileHeader.SessionID)
		if w != nil || !errors.Is(err, ErrArchiveRead) || !os.SameFile(before, idleStat(t, path)) || !bytes.Equal(cold, idleBytes(t, path)) {
			t.Fatalf("damaged archive: admitted=%t, err=%v", w != nil, err)
		}
		if _, err := os.Lstat(restoreStagePath(path)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("partial restore remained: %v", err)
		}
	}
}

func TestIdleConcurrentRestore(t *testing.T) {
	w, path := newRecordWriter(t)
	first := idleRecord(t, w, strings.Repeat("z", 128<<10))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	plain := idleBytes(t, path)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(archivefixture.Encode(t, plain)); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	cold := idleBytes(t, path)
	var mismatch *SessionIDMismatchError
	if bad, _, err := OpenWriterForSession(path, "other"); bad != nil || !errors.As(err, &mismatch) || !bytes.Equal(cold, idleBytes(t, path)) {
		t.Errorf("wrong session admitted=%v err=%v", bad != nil, err)
	}
	reader, err := OpenHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	// Both opens complete against the archive before either claims the file.
	ready, release := make(chan struct{}, 2), make(chan struct{})
	type result struct {
		w   *Writer
		err error
	}
	writers := make(chan result, 2)
	for _, fs := range []afero.Fs{afero.NewOsFs(), &syncFaultFS{Fs: renamedDisk{afero.NewOsFs()}}} {
		go func() {
			opened := false
			resume, _, err := OpenWriterForSessionWithFS(afterOpenFs{Fs: fs, afterOpen: func() {
				if !opened {
					opened = true
					ready <- struct{}{}
					<-release
				}
			}}, path, sharedFileHeader.SessionID)
			writers <- result{resume, err}
		}()
	}
	<-ready
	<-ready
	close(release)
	a, b := <-writers, <-writers
	if a.err != nil || b.err != nil {
		t.Fatalf("restore: %v, %v", a.err, b.err)
	}
	defer a.w.Close()
	defer b.w.Close()
	if !bytes.Equal(idleBytes(t, path), plain) {
		t.Fatal("restore changed plain bytes")
	}
	r := idleRecord(t, a.w, "first append")
	s := idleRecord(t, b.w, "second append")
	if r.Offset != first.Offset+first.Length || s.Offset != r.Offset+r.Length || int64(len(idleBytes(t, path))) != s.Offset+s.Length {
		t.Fatal("overlapping restores did not share the original prefix and one tail")
	}
	if got, err := io.ReadAll(reader); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("retired archive: %d bytes, %v", len(got), err)
	}
}

func TestNewWriterCreatesOwnerOnlyTranscriptDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessions")
	w, err := NewWriterNoSync(filepath.Join(dir, "s.transcript.jsonl"), Header{SessionID: "s"})
	if err != nil {
		t.Fatalf("NewWriterNoSync: %v", err)
	}
	defer func() { _ = w.Close() }()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Fatalf("transcript dir mode = %#o, want 0700", got)
	}
}
