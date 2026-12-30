//go:build linux || darwin

package execenv

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/sandbox"
)

// admitReadFD's streamed flag mirrors openRegularFollow's on the sandboxed
// arm: a regular file whose path names pseudo-filesystem content keeps
// O_NONBLOCK — the runtime poller owns the descriptor, so the capped read's
// deadline can interrupt a stream like /proc/kmsg that never yields — while
// an ordinary regular file gets the ordinary blocking descriptor back.
func TestAdmitReadFDKeepsNonblockingForStreamedRegulars(t *testing.T) {
	// Not parallel: stubPseudoFsRoots swaps the package's root list.
	root := t.TempDir()
	pseudo := filepath.Join(root, "pseudo")
	if err := os.MkdirAll(pseudo, 0o755); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(pseudo, "keep.txt")
	if err := os.WriteFile(keep, []byte("needle\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(root, "plain.txt")
	if err := os.WriteFile(plain, []byte("needle\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stubPseudoFsRoots(t, pseudo)

	for _, tc := range []struct {
		name     string
		path     string
		streamed bool
		wantSet  bool
	}{
		{"pseudo-rooted regular file", keep, true, true},
		{"ordinary regular file", plain, false, false},
	} {
		fd, err := unix.Open(tc.path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
		if err != nil {
			t.Fatalf("%s: open: %v", tc.name, err)
		}
		f, err := admitReadFD(fd, tc.path, false, tc.streamed)
		if err != nil {
			t.Fatalf("%s: admit: %v", tc.name, err)
		}
		set := fdNonblocking(t, f)
		_ = f.Close()
		if set != tc.wantSet {
			t.Fatalf("%s: O_NONBLOCK set = %v, want %v", tc.name, set, tc.wantSet)
		}
	}
}

// The sandboxed arm reads a named target under a (stubbed) pseudo root the
// same way: its matches come back, and keeping the nonblocking flag on a real
// disk file changes nothing about what the search finds.
func TestSandboxedGrepReadsAStubbedPseudoRootedRegularFile(t *testing.T) {
	// Not parallel: stubPseudoFsRoots swaps the package's root list.
	env, _, worktree := sandboxedEnv(t, sandbox.ModeRestricted)
	pseudo := filepath.Join(worktree, "pseudo")
	if err := os.MkdirAll(pseudo, 0o755); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(pseudo, "keep.txt")
	if err := os.WriteFile(keep, []byte("needle here\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stubPseudoFsRoots(t, pseudo)

	got, err := env.Grep(t.Context(), "needle", keep, "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	if want := "1:needle here"; got != want {
		t.Fatalf("sandboxed named pseudo-rooted regular = %q, want %q", got, want)
	}
}

// Grep on a real never-ending file terminates and reports nothing. /dev/zero
// reads forever while stat reports no size to warn the reader — the shape the
// 4GB-container OOM hit through /proc/kcore (#4480) — so this test only
// finishes because the capped read stops after grepMaxFileBytes and the walk
// skips the file. Naming the device also pins that the /dev skip a walk
// applies never blocks reading a file the caller explicitly targeted.
func TestGrepTerminatesOnADeviceFileNamedAsTheTarget(t *testing.T) {
	t.Parallel()
	env := NewLocalExecutionEnvironment(t.TempDir())
	defer env.Cleanup()
	env.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }

	got, err := env.Grep(t.Context(), "needle", "/dev/zero", "", false, 100, "content")
	if err != nil {
		t.Fatalf("grep /dev/zero: %v", err)
	}
	if got != "" {
		t.Fatalf("grep /dev/zero = %q, want no matches from a zero stream", got)
	}

	got, err = env.Grep(t.Context(), "needle", "/dev/null", "", false, 100, "content")
	if err != nil {
		t.Fatalf("grep /dev/null: %v", err)
	}
	if got != "" {
		t.Fatalf("grep /dev/null = %q, want the empty file's absence of matches", got)
	}
}

// /dev/ptmx is a device named as the search target: admitted, since naming
// a device is a deliberate request, and its read blocks until the slave side
// writes — an idle pty master. The capped read must not outlive its context:
// cancellation has to interrupt the blocked read, where the admitted
// descriptor with O_NONBLOCK cleared sat in read(2) with no deadline and no
// way for the byte cap to act (#4574 round 3, HIGH). Before the fix this
// test's grep goroutine never returns on its own; the watchdog records the
// failure in bounded time and the blocked goroutine is left to the runner.
func TestGrepCancelsABlockedAdmittedStream(t *testing.T) {
	t.Parallel()
	env := NewLocalExecutionEnvironment(t.TempDir())
	defer env.Cleanup()
	env.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }

	// On some hosts /dev/ptmx is a symlink. Name the device itself so the
	// search reaches the blocking read even when it ignores symlink entries.
	device, err := filepath.EvalSymlinks("/dev/ptmx")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := env.Grep(ctx, "needle", device, "", false, 100, "content")
		done <- err
	}()
	// No awaitable marks the moment the read blocks, so cancellation rides a
	// tripwire window instead. Either ordering is correct once the read
	// honors the context: cancelled before the open, the search answers at
	// the open; cancelled while blocked, the deadline watcher wakes it.
	select {
	case err := <-done:
		t.Fatalf("the pty-master search returned before cancellation: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	cancel()

	// The read must answer the cancellation promptly, not when a slave
	// writes. The ceiling is a tripwire: the awaitable is the done channel,
	// and only a blocked read can miss it.
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled blocked stream read = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("the blocked admitted-stream read did not return within 10s of cancellation")
	}
}

// mkGrepFifoDir lays a real match beside two readerless FIFOs: one a walk
// reaches, one named as a search target. Neither ever gets a writer, so any
// blocking open of either hangs forever — the shape #4574 round 1's HIGH
// finding reproduced under /tmp and /run once a path=/ search took the native
// walk, whose os.DirFS opens block and whose byte cap only applies after a
// successful open.
func mkGrepFifoDir(t *testing.T) (root, walkFifo, namedFifo string) {
	t.Helper()
	root = t.TempDir()
	walkFifo = filepath.Join(root, "pipe")
	namedFifo = filepath.Join(root, "named-pipe")
	if err := os.WriteFile(filepath.Join(root, "real.txt"), []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, fifo := range []string{walkFifo, namedFifo} {
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatalf("mkfifo %s: %v", fifo, err)
		}
	}
	return root, walkFifo, namedFifo
}

// A reachable readerless FIFO cannot block a search's completion or its
// cancellation: the walk skips it in the unreadable-file class instead of
// blocking at open until a writer appears, and a cancelled search answers
// with the cancellation rather than waiting behind one. The two searches
// only return because the open is nonblocking and type-checked — before that
// fix this test hung until go test's timeout killed it.
func TestGrepSkipsReaderlessFifosWithoutBlocking(t *testing.T) {
	t.Parallel()
	root, _, namedFifo := mkGrepFifoDir(t)
	env := NewLocalExecutionEnvironment(root)
	defer env.Cleanup()
	env.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }

	got, err := env.Grep(t.Context(), "needle", root, "", false, 100, "files_with_matches")
	if err != nil {
		t.Fatal(err)
	}
	if want := "real.txt"; got != want {
		t.Fatalf("walk past a readerless FIFO = %q, want only %q", got, want)
	}

	got, err = env.Grep(t.Context(), "needle", namedFifo, "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Fatalf("readerless FIFO named as the target = %q, want it skipped without a match", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := env.Grep(ctx, "needle", root, "", false, 100, "files_with_matches"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled search over a tree holding a FIFO = %v, want the cancellation itself", err)
	}
}
