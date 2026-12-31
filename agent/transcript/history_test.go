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
)

func TestHistoryGeneration(t *testing.T) {
	w, path := newRecordWriter(t)
	if _, err := w.Record(steeringTurn(strings.Repeat("a", 4<<20)), RecordOptions{Door: DoorSynced}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := OpenHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	original, err := plain.Stat()
	if err != nil {
		t.Fatal(err)
	}
	stage, err := os.CreateTemp(filepath.Dir(path), "stage-*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stage.Write(archivefixture.Encode(t, raw)); err != nil {
		t.Fatal(err)
	}
	if err := stage.Close(); err != nil {
		t.Fatal(err)
	}
	replace := func(src string) {
		t.Helper()
		if err := os.Chtimes(src, original.ModTime(), original.ModTime()); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(src, path); err != nil {
			t.Fatal(err)
		}
	}
	replace(stage.Name())
	archived, err := OpenHistoryFile(os.Open(path))
	if err != nil {
		t.Fatal(err)
	}
	info, err := StatHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	disk, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if disk.Size() >= original.Size() || info.Size() != original.Size() || !info.ModTime().Equal(original.ModTime()) {
		t.Fatalf("logical size=%d physical=%d original=%d mtime=%v", info.Size(), disk.Size(), original.Size(), info.ModTime())
	}
	if disk.Sys() == nil || !reflect.DeepEqual(info.Sys(), disk.Sys()) || os.SameFile(original, disk) {
		t.Fatal("stat lost the archive's physical identity")
	}
	updated := bytes.Replace(raw, bytes.Repeat([]byte{'a'}, 32), bytes.Repeat([]byte{'b'}, 32), 1)
	if bytes.Equal(raw, updated) {
		t.Fatal("replacement must change the content")
	}
	if err := os.WriteFile(stage.Name(), updated, 0600); err != nil {
		t.Fatal(err)
	}
	replace(stage.Name())
	current, err := OpenHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	defer current.Close()
	for _, check := range []struct {
		h    History
		data []byte
	}{{plain, raw}, {archived, raw}, {current, updated}} {
		const off = 4<<20 - 8
		var sample [32]byte
		if n, err := check.h.ReadAt(sample[:], off); err != nil || n != len(sample) || !bytes.Equal(sample[:], check.data[off:off+len(sample)]) {
			t.Fatalf("boundary read: %d, %v", n, err)
		}
		if got, err := io.ReadAll(check.h); err != nil || !bytes.Equal(got, check.data) {
			t.Fatalf("read generation: %d bytes, %v", len(got), err)
		}
		end := int64(len(check.data))
		if pos, err := check.h.Seek(-1, io.SeekEnd); pos != end-1 || err != nil {
			t.Fatalf("end seek: %d, %v", pos, err)
		}
		if n, err := check.h.ReadAt(sample[:], end-1); n != 1 || sample[0] != '\n' || !errors.Is(err, io.EOF) {
			t.Fatalf("short read: %d, %v", n, err)
		}
	}
	if err := archived.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := archived.ReadAt(make([]byte, 1), original.Size()-1); n != 0 || err == nil {
		t.Fatalf("closed reader returned cached history: %d, %v", n, err)
	}
}

func TestHistoryChecksArchiveSessionOnPinnedDescriptor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.transcript.jsonl")
	other := []byte("{\"kind\":\"header\",\"format_version\":2,\"session_id\":\"b\"}\n")
	if err := os.WriteFile(path, archivefixture.Encode(t, other), 0600); err != nil {
		t.Fatal(err)
	}
	if info, err := StatHistory(path); err != nil || info.Size() != int64(len(other)) {
		t.Fatalf("stat misplaced archive: %v, %v", info, err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// A path re-open would see the correct replacement and admit the wrong bytes.
	if err := os.Rename(path, path+".probe"); err != nil {
		t.Fatal(err)
	}
	current := []byte("{\"kind\":\"header\",\"format_version\":2,\"session_id\":\"a\"}\n")
	if err := os.WriteFile(path, archivefixture.Encode(t, current), 0600); err != nil {
		t.Fatal(err)
	}
	h, err := OpenHistoryFile(f, nil)
	mismatch, ok := errors.AsType[*SessionIDMismatchError](err)
	if h != nil || !ok || mismatch.HeaderSessionID != "b" || mismatch.RequestedSessionID != "a" || !errors.Is(err, ErrArchiveRead) {
		t.Fatalf("open pinned archive: %T, %v", h, err)
	}
	if _, err := f.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("rejected descriptor still open: %v", err)
	}
	h, err = OpenHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if data, err := io.ReadAll(h); err != nil || !bytes.Equal(data, current) {
		t.Fatalf("replacement read: %q, %v", data, err)
	}
}

func TestHistoryIdentification(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history")
	for _, tc := range []struct {
		data string
		want error
	}{
		{"", ErrUnsupportedFormat}, {"not a transcript\n", ErrUnsupportedFormat},
		{"P*", ErrArchiveRead}, {"P*M\x18", ErrArchiveRead}, {"{*M\x18\x00", ErrArchiveRead},
		{" \t{\"kind\":\"header\",\"format_version\":1}\n", nil},
	} {
		if err := os.WriteFile(path, []byte(tc.data), 0600); err != nil {
			t.Fatal(err)
		}
		info, err := StatHistory(path)
		if errors.Is(tc.want, ErrArchiveRead) {
			if !errors.Is(err, ErrArchiveRead) {
				t.Errorf("stat damaged archive %q: %v", tc.data, err)
			}
		} else if err != nil || info.Size() != int64(len(tc.data)) {
			t.Errorf("stat plain history %q: %v, %v", tc.data, info, err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		h, err := OpenHistoryFile(f, nil)
		if !errors.Is(err, tc.want) {
			t.Fatalf("open %q: %v, want %v", tc.data, err, tc.want)
		}
		if errors.Is(err, ErrMissingHeader) != (tc.data == "") {
			t.Fatalf("missing header classification for %q: %v", tc.data, err)
		}
		if err != nil {
			if _, err := f.Stat(); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("descriptor still open: %v", err)
			}
			continue
		}
		if got, err := io.ReadAll(h); err != nil || string(got) != tc.data {
			t.Fatalf("plain read: %q, %v", got, err)
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
