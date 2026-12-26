package artifactstore

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func TestStorePutOpenRoundTrip(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	want := []byte("first\x00second\n")
	ref, err := s.Put(want)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ref, "artifact:") {
		t.Fatalf("ref=%q", ref)
	}
	if len(ref) != len("artifact:")+32 {
		t.Fatalf("ref length = %d, want %d: %q", len(ref), len("artifact:")+32, ref)
	}
	for _, c := range ref[len("artifact:"):] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			t.Fatalf("ref contains non-lowercase-hex ID: %q", ref)
		}
	}

	f, err := s.Open(ref)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestStoreRejectsPathsAndUnknownRefs(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Open("artifact:../../etc/passwd"); !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("err=%v", err)
	}
	if _, err := s.Open("artifact:00112233445566778899aabbccddeeff"); !errors.Is(err, ErrExpired) {
		t.Fatalf("err=%v", err)
	}
}

func TestStorePermissionsAndClose(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	dirInfo, err := os.Stat(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := dirInfo.Mode().Perm(); got != 0o700 {
		t.Fatalf("directory mode = %o, want 700", got)
	}

	ref, err := s.Put([]byte("permissions"))
	if err != nil {
		t.Fatal(err)
	}
	path := s.refs[ref]
	fileInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fileInfo.Mode().Perm(); got != 0o600 {
		t.Fatalf("file mode = %o, want 600", got)
	}

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("directory after close: %v", err)
	}
	if _, err := s.Open(ref); !errors.Is(err, ErrExpired) {
		t.Fatalf("open after close: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestStoreFileModeUnderRestrictiveUmask(t *testing.T) {
	if os.Getenv("ARTIFACTSTORE_UMASK_HELPER") == "1" {
		// A coverage-instrumented binary writes its profile during exit, after
		// this function returns, and those writes inherit the helper's 0777
		// umask. Deferred so the t.Fatal paths relax it too; otherwise a real
		// assertion failure is reported as a coverage-report error instead.
		defer relaxUmask()
		s, err := New(os.Getenv("ARTIFACTSTORE_UMASK_BASE"))
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		ref, err := s.Put([]byte("restrictive umask"))
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(s.refs[ref])
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("file mode under umask 0777 = %o, want 600", got)
		}
		return
	}
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no process umask")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skipf("restrictive-umask shell helper unavailable: %v", err)
	}

	cmd := exec.Command("sh", "-c", "umask 0777; exec \"$1\" -test.run '^TestStoreFileModeUnderRestrictiveUmask$' -test.v", "artifactstore-umask", os.Args[0])
	cmd.Env = append(os.Environ(), "ARTIFACTSTORE_UMASK_HELPER=1", "ARTIFACTSTORE_UMASK_BASE="+t.TempDir())
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("restrictive-umask helper: %v\n%s", err, output)
	}
}

func TestStorePutAfterClose(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := s.Put([]byte("must not be written")); !errors.Is(err, ErrExpired) {
		t.Fatalf("Put after Close: %v", err)
	}
	if _, err := os.Stat(s.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("directory after Put following Close: %v", err)
	}
}

func TestStoreConcurrentPutOpen(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	const workers = 32
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func(i int) {
			defer wg.Done()
			want := []byte{byte(i), 0, '\n', byte(255 - i)}
			ref, err := s.Put(want)
			if err != nil {
				t.Errorf("Put: %v", err)
				return
			}
			f, err := s.Open(ref)
			if err != nil {
				t.Errorf("Open: %v", err)
				return
			}
			got, readErr := io.ReadAll(f)
			closeErr := f.Close()
			if readErr != nil {
				t.Errorf("ReadAll: %v", readErr)
			}
			if closeErr != nil {
				t.Errorf("file Close: %v", closeErr)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("got %v want %v", got, want)
			}
		}(i)
	}
	wg.Wait()

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestStorePutCloseRaceDoesNotLeak(t *testing.T) {
	for range 32 {
		s, err := New(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		wg.Add(2)
		var putRef string
		var putErr error
		go func() {
			defer wg.Done()
			putRef, putErr = s.Put([]byte("race"))
		}()
		go func() {
			defer wg.Done()
			if err := s.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		}()
		wg.Wait()

		if putErr == nil {
			if _, err := s.Open(putRef); !errors.Is(err, ErrExpired) {
				t.Errorf("open raced ref after close: %v", err)
			}
		} else if !errors.Is(putErr, ErrExpired) {
			t.Errorf("Put: %v", putErr)
		}
		if _, err := os.Stat(s.dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("directory after race: %v", err)
		}
	}
}

func TestStoreOpenCloseRaceIsLinearizable(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	want := []byte("mapped bytes\x00\n")
	ref, err := s.Put(want)
	if err != nil {
		t.Fatal(err)
	}

	const openers = 32
	start := make(chan struct{})
	ready := make(chan struct{}, openers+1)
	type openResult struct {
		data []byte
		err  error
	}
	results := make(chan openResult, openers)
	var wg sync.WaitGroup
	wg.Add(openers)
	for range openers {
		go func() {
			defer wg.Done()
			ready <- struct{}{}
			<-start
			f, err := s.Open(ref)
			if err != nil {
				results <- openResult{err: err}
				return
			}
			data, readErr := io.ReadAll(f)
			closeErr := f.Close()
			if readErr != nil {
				results <- openResult{err: readErr}
				return
			}
			if closeErr != nil {
				results <- openResult{err: closeErr}
				return
			}
			results <- openResult{data: data}
		}()
	}
	closeResult := make(chan error, 1)
	go func() {
		ready <- struct{}{}
		<-start
		closeResult <- s.Close()
	}()
	for range openers + 1 {
		<-ready
	}
	close(start)
	wg.Wait()
	if err := <-closeResult; err != nil {
		t.Fatal(err)
	}
	close(results)
	for result := range results {
		if result.err != nil && !errors.Is(result.err, ErrExpired) {
			t.Errorf("Open during Close: %v", result.err)
			continue
		}
		if result.err == nil && !bytes.Equal(result.data, want) {
			t.Errorf("opened bytes = %q, want %q", result.data, want)
		}
	}
	if _, err := os.Stat(s.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("directory after Open/Close race: %v", err)
	}
}

func TestNewStore(t *testing.T) {
	tests := []struct {
		name    string
		base    func(t *testing.T) string
		wantErr bool
	}{
		{
			name: "creates store directory",
			base: func(t *testing.T) string { return t.TempDir() },
		},
		{
			name: "rejects non-directory base",
			base: func(t *testing.T) string {
				nonDir := filepath.Join(t.TempDir(), "notadir")
				if err := os.WriteFile(nonDir, []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
				return nonDir
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := New(tt.base(t))
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error for non-directory base")
				}
				return
			}
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			t.Cleanup(func() { _ = s.Close() })
			if s.dir == "" {
				t.Fatal("expected non-empty dir")
			}
		})
	}
}

func TestStoreRoundTrip(t *testing.T) {
	tests := []struct {
		name string
		data []byte
	}{
		{name: "binary payload", data: []byte("first\x00second\n")},
		{name: "text payload", data: []byte("hello artifact store")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })

			ref, err := s.Put(tt.data)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(ref, "artifact:") {
				t.Fatalf("ref=%q", ref)
			}
			if len(ref) != len("artifact:")+32 {
				t.Fatalf("ref length = %d, want %d: %q", len(ref), len("artifact:")+32, ref)
			}
			for _, c := range ref[len("artifact:"):] {
				if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
					t.Fatalf("ref contains non-lowercase-hex ID: %q", ref)
				}
			}

			f, err := s.Open(ref)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(f)
			_ = f.Close()
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, tt.data) {
				t.Fatalf("got %q want %q", got, tt.data)
			}
		})
	}
}

func TestStoreOpenErrors(t *testing.T) {
	tests := []struct {
		name    string
		ref     string
		wantErr error
	}{
		{name: "path traversal ref", ref: "artifact:../../etc/passwd", wantErr: ErrInvalidRef},
		{name: "malformed ref", ref: "not-a-valid-ref", wantErr: ErrInvalidRef},
		{name: "unknown valid ref", ref: "artifact:00112233445566778899aabbccddeeff", wantErr: ErrExpired},
		{name: "valid ref not registered", ref: "artifact:0123456789abcdef0123456789abcdef", wantErr: ErrExpired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			if _, err := s.Open(tt.ref); !errors.Is(err, tt.wantErr) {
				t.Fatalf("Open(%q) error = %v, want %v", tt.ref, err, tt.wantErr)
			}
		})
	}
}

func TestStoreClosedOperations(t *testing.T) {
	tests := []struct {
		name       string
		putBefore  bool
		afterClose func(t *testing.T, s *Store, ref string)
	}{
		{
			name: "put after close",
			afterClose: func(t *testing.T, s *Store, _ string) {
				if _, err := s.Put([]byte("must not be written")); !errors.Is(err, ErrExpired) {
					t.Fatalf("Put after Close: %v", err)
				}
				if _, err := os.Stat(s.dir); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("directory after Put following Close: %v", err)
				}
			},
		},
		{
			name:      "open after close",
			putBefore: true,
			afterClose: func(t *testing.T, s *Store, ref string) {
				if _, err := s.Open(ref); !errors.Is(err, ErrExpired) {
					t.Fatalf("Open after Close: %v", err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			var ref string
			if tt.putBefore {
				ref, err = s.Put([]byte("data"))
				if err != nil {
					t.Fatalf("Put: %v", err)
				}
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			tt.afterClose(t, s, ref)
		})
	}
}
