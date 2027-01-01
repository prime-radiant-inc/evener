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
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"primeradiant.com/evener/agent/transcript/internal/archivefixture"
)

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
