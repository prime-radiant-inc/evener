//go:build linux || darwin

package transcript

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/transcript/internal/archivefixture"

	"github.com/spf13/afero"

	"primeradiant.com/evener/fuzz/fault"
)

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
