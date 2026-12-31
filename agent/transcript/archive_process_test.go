//go:build linux || darwin

package transcript

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/internal/testswap"
)

func TestIdleProcessPublisher(t *testing.T) {
	op, path, phase := flag.Arg(0), flag.Arg(1), flag.Arg(2)
	if op != "idle-convert" && op != "idle-restore" {
		return
	}
	testswap.Swap(t, &idlePublicationBarrier, func(dir *os.File, published bool) {
		if published == (phase != "before") {
			pauseIdleProcess(t)
			if phase == "deny" {
				if err := dir.Close(); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
	var err error
	if op == "idle-convert" {
		var published bool
		published, err = new(IdleBatch).ArchiveIdle(t.Context(), path, sharedFileHeader.SessionID, time.Now(), publishIdle)
		if !published {
			t.Fatalf("conversion did not publish: %v", err)
		}
	} else {
		var w *Writer
		w, _, err = OpenWriterForSession(path, sharedFileHeader.SessionID)
		if w != nil {
			_ = w.Close()
			t.Fatal("writer returned before directory sync")
		}
	}
	if phase != "deny" || !errors.Is(err, fsatomic.ErrPublished) || !errors.Is(err, os.ErrClosed) {
		t.Fatalf("unexpected publication result: %v", err)
	}
}

// The child reports the publication boundary on stdout and
// blocks on stdin until the parent releases it or kills the process.
func startIdleProcess(t *testing.T, op, path, phase string) func() {
	t.Helper()
	test := "TestIdleProcessPublisher"
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+test+"$", "--", "idle-"+op, path, phase)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			cancel()
			_ = cmd.Wait()
		}
	})
	var ready [1]byte
	if _, err := io.ReadFull(stdout, ready[:]); err != nil || ready[0] != 1 {
		out, _ := io.ReadAll(stdout)
		t.Fatalf("%s missed %s barrier: %v, %v: %s%s", op, phase, err, cmd.Wait(), ready[:], out)
	}
	return func() {
		t.Helper()
		if phase == "before" || phase == "after" {
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err == nil || cmd.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL || ctx.Err() != nil {
				t.Fatalf("expected SIGKILL: %v, context: %v", err, ctx.Err())
			}
			return
		}
		if _, err := stdin.Write([]byte{1}); err != nil {
			t.Fatal(err)
		}
		out, err := io.ReadAll(stdout)
		if waitErr := cmd.Wait(); err != nil || waitErr != nil {
			t.Fatalf("%s: %v, %v: %s", op, err, waitErr, out)
		}
	}
}
func requireLateAppend(t *testing.T, got, plain []byte) {
	t.Helper()
	var entries []Entry
	result, err := Scan(t.Context(), bytes.NewReader(got), 0, func(_ []byte, entry Entry) error {
		entries = append(entries, entry)
		return nil
	})
	if err != nil || result.TornTail || !bytes.HasPrefix(got, plain) || len(entries) != 2 || entries[1].Seq != 1 || entries[1].Turn.Message.Text() != "late" {
		t.Fatalf("want original bytes and one late entry: got %d entries, torn=%t, %v", len(entries), result.TornTail, err)
	}
}

func TestIdleProcessRestoreFileLimit(t *testing.T) {
	if flag.Arg(0) == "idle-limited" {
		// Only this child has a low file ceiling. Do not fill the shared disk.
		signal.Ignore(syscall.SIGXFSZ)
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 4096, Max: 4096}); err != nil {
			t.Fatal(err)
		}
		w, _, err := OpenWriterForSession(flag.Arg(1), sharedFileHeader.SessionID)
		if w != nil || !errors.Is(err, syscall.EFBIG) {
			t.Fatalf("writer admitted=%v, restore error=%v", w != nil, err)
		}
		return
	}
	path, plain := idleProcessFixture(t)
	requireIdleConversion(t, path, true)
	cold := idleStat(t, path)
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestIdleProcessRestoreFileLimit$", "--", "idle-limited", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("limited restore: %v: %s", err, out)
	}
	requireIdleRestoreRetry(t, path, cold, plain)
}

func requireIdleRestoreRetry(t *testing.T, path string, cold os.FileInfo, plain []byte) {
	t.Helper()
	if !os.SameFile(cold, idleStat(t, path)) || !bytes.Equal(idleLogicalBytes(t, path), plain) {
		t.Fatal("limited restore changed the archive")
	}
	if _, err := os.Lstat(restoreStagePath(path)); !os.IsNotExist(err) {
		t.Fatalf("incomplete stage: %v", err)
	}
	w := openSharedFileWriter(t, path)
	idleRecord(t, w, "late")
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	requireLateAppend(t, idleLogicalBytes(t, path), plain)
}

func TestIdleProcessPublication(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"convert", "restore"} {
		for _, phase := range []string{"before", "after", "deny"} {
			t.Run(op+"/"+phase, func(t *testing.T) {
				if phase == "deny" && os.Geteuid() == 0 {
					t.Skip("root can open the unreadable directory")
				}
				path, plain := idleProcessFixture(t)
				if op == "restore" {
					requireIdleConversion(t, path, true)
				}
				finish := startIdleProcess(t, op, path, phase)
				if release, err := GuardRemoval(path); !errors.Is(err, syscall.EWOULDBLOCK) {
					if release != nil {
						release()
					}
					t.Fatalf("removal admitted at %s: %v", phase, err)
				}
				current, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer current.Close()
				if err := syscall.Flock(int(current.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
					t.Fatalf("canonical inode not fenced at %s: %v", phase, err)
				}
				dir := filepath.Dir(path)
				if phase == "deny" {
					if err := os.Chmod(dir, 0300); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
				}
				finish()
				stage := idleStagePath(path)
				if op == "restore" {
					stage = restoreStagePath(path)
				}
				_, err = os.Lstat(stage)
				if phase == "before" && err != nil || phase != "before" && !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("stage after %s: %v", phase, err)
				}
				wantPlain := (op == "convert") == (phase == "before")
				if bytes.Equal(idleBytes(t, path), plain) != wantPlain || !bytes.Equal(idleLogicalBytes(t, path), plain) {
					t.Fatal("unexpected canonical generation or logical bytes")
				}
				if phase == "deny" {
					w, _, err := OpenWriterForSession(path, sharedFileHeader.SessionID)
					if w != nil || !errors.Is(err, os.ErrPermission) {
						t.Fatalf("writer admitted before directory sync: %v", err)
					}
					if err := os.Chmod(dir, 0700); err != nil {
						t.Fatal(err)
					}
				}
				w := openSharedFileWriter(t, path)
				idleRecord(t, w, "late")
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				if op == "convert" && phase == "before" {
					// The interrupted conversion stage predates this append.
					ageIdleFile(t, path)
					requireIdleConversion(t, path, true)
				}
				if _, err := os.Lstat(stage); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("abandoned stage: %v", err)
				}
				requireLateAppend(t, idleLogicalBytes(t, path), plain)
			})
		}
	}
}
func pauseIdleProcess(t *testing.T) {
	t.Helper()
	if _, err := os.Stdout.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	var release [1]byte
	if _, err := io.ReadFull(os.Stdin, release[:]); err != nil {
		t.Fatal(err)
	}
}
