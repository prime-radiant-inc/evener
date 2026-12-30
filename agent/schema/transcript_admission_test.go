//go:build unix

package schema

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/internal/testwait"
)

// The stripe is process-wide. Run alone so an unrelated writer cannot contend
// with the positive control.
func TestTranscriptAdmissionMetadata(t *testing.T) {
	const id = "admission-target"
	if dir := os.Getenv("EVENER_TEST_ADMISSION_HOLDER"); dir != "" {
		err := WithSessionMetaWriteLock(dir, id, func() error {
			ready := os.NewFile(3, "ready")
			defer ready.Close()
			if _, err := ready.Write([]byte{1}); err != nil {
				return err
			}
			_, err := io.Copy(io.Discard, os.Stdin)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	dir := t.TempDir()
	path := filepath.Join(SessionsDir(dir), id+SessionMetaLockSuffix)
	if err := SaveSessionMeta(dir, SessionMeta{ID: id}); err != nil {
		t.Fatal(err)
	}
	try := func(t *testing.T, want bool) {
		t.Helper()
		const sibling = "admission-sibling"
		result := make(chan error, 1)
		go func() {
			releaseSibling, err := TryPublishTranscript(dir, sibling)
			if err != nil {
				result <- err
				return
			}
			publish, err := TryPublishTranscript(dir, id)
			if err != nil {
				releaseSibling()
				result <- err
				return
			}
			called := false
			ok, err := TryWithSessionMetaWriteLock(dir, id, func() error {
				called = true
				return nil
			})
			publish()
			releaseSibling()
			if ok != want || called != want {
				err = errors.New("unexpected metadata exclusion result")
			}
			result <- err
		}()
		if err := testwait.Receive(t, "nonblocking metadata attempt", result); err != nil {
			t.Fatal(err)
		}
		unlock, waited, err := AdmitTranscript(t.Context(), dir, sibling)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		if waited {
			t.Fatal("sibling blocked on a deferred publication")
		}
		if release, err := TryPublishTranscript(dir, sibling); err == nil {
			release()
			t.Fatal("publication admitted over a foreground owner")
		}
	}
	try(t, true)
	t.Run("stripe", func(t *testing.T) {
		mu := sessionMetaWriteLock(id)
		mu.Lock()
		defer mu.Unlock()
		try(t, false)
	})
	t.Run("other process", func(t *testing.T) {
		ready, signal, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer ready.Close()
		defer signal.Close()
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestTranscriptAdmissionMetadata$")
		cmd.Env = append(os.Environ(), "EVENER_TEST_ADMISSION_HOLDER="+dir)
		cmd.ExtraFiles = []*os.File{signal}
		var diagnostic bytes.Buffer
		cmd.Stderr = &diagnostic
		hold, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = hold.Close()
			if err := cmd.Wait(); err != nil || diagnostic.Len() != 0 {
				t.Errorf("metadata holder: %v %s", err, diagnostic.Bytes())
			}
		}()
		_ = signal.Close()
		if _, err := io.ReadFull(ready, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		try(t, false)
	})
	try(t, true)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if ok, err := TryWithSessionMetaWriteLock(dir, id, nil); ok || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("absent sidecar: ok=%v err=%v", ok, err)
	}
	if err := os.Symlink(SessionMetaPath(dir, id), path); err != nil {
		t.Fatal(err)
	}
	if ok, err := TryWithSessionMetaWriteLock(dir, id, nil); ok || err == nil {
		t.Fatalf("symlink sidecar: ok=%v err=%v", ok, err)
	}
}
