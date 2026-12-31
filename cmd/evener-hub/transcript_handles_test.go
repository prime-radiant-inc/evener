//go:build linux || darwin

package hub

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/identifier"
)

func legacyHandleTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	var fs unix.Statfs_t
	if err := unix.Statfs(dir, &fs); err != nil {
		t.Fatal(err)
	}
	if !nativeHandleTestVolume(&fs) {
		t.Skip("requires a supported local filesystem for the temporary directory")
	}
	return dir
}

func requireLegacyHandlesClear(t *testing.T, pin *os.File, want bool) {
	t.Helper()
	if handlesClear, err := checkLegacyTranscriptHandles(pin); err != nil || handlesClear != want {
		t.Fatalf("legacy handles clear = %t, %v; want %t, nil", handlesClear, err, want)
	}
}

func TestLegacyTranscriptHandlesIndependentOpen(t *testing.T) {
	w, err := os.CreateTemp(legacyHandleTestDir(t), "history")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	pin, err := identifier.OpenRegularNoFollow(w.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	requireLegacyHandlesClear(t, pin, false)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	requireLegacyHandlesClear(t, pin, true)

	// A successful check must release its lease before the pin is closed.
	next, err := os.OpenFile(pin.Name(), os.O_WRONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := next.Close(); err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(pin.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	requireLegacyHandlesClear(t, pin, runtime.GOOS == "linux")
}

func TestLegacyTranscriptHandlesInheritedWriter(t *testing.T) {
	path := filepath.Join(legacyHandleTestDir(t), "history")
	w, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := w.WriteString("first\n"); err != nil {
		t.Fatal(err)
	}

	// Only the child retains fd 3. Hold it before exec, then again after its
	// final append, without giving either image a path to reopen.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c",
		`read -r start && exec /bin/sh -c 'printf "last\n" >&3 && printf X && read -r stop'`)
	cmd.Env = []string{}
	cmd.ExtraFiles = []*os.File{w}
	cmd.Stderr = os.Stderr
	control, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	events, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	pin, err := identifier.OpenRegularNoFollow(path)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	requireLegacyHandlesClear(t, pin, false)
	if _, err := io.WriteString(control, "go\n"); err != nil {
		t.Fatal(err)
	}
	var ack [1]byte
	if _, err := io.ReadFull(events, ack[:]); err != nil || ack[0] != 'X' {
		t.Fatalf("waiting for append: %q, %v", ack, err)
	}
	requireLegacyHandlesClear(t, pin, false)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	var exit *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("expected killed writer, got %v", err)
	}
	requireLegacyHandlesClear(t, pin, true)
	if got, err := io.ReadAll(pin); err != nil || string(got) != "first\nlast\n" {
		t.Fatalf("pinned bytes = %q, %v", got, err)
	}
}

func TestLegacyTranscriptHandlesInvalidPin(t *testing.T) {
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	w, err := os.CreateTemp(dir.Name(), "history")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	closed, err := os.Open(w.Name())
	if err != nil {
		t.Fatal(err)
	}
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	for _, f := range []*os.File{dir, w, closed} {
		if handlesClear, err := checkLegacyTranscriptHandles(f); handlesClear || err == nil {
			t.Errorf("invalid pin %s: clear = %t, err = %v", f.Name(), handlesClear, err)
		}
	}
}
