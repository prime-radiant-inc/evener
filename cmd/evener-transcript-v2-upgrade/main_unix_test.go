//go:build linux || darwin

package transcriptv2upgrade

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/internal/testswap"
)

func TestUpgradeInterruptedAfterBackup(t *testing.T) {
	if flag.Arg(0) == "interrupt-upgrade" {
		testswap.Swap(t, &beforeTranscriptRename, func(string) {
			if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
		})
		t.Fatal(replaceTranscript(mustPrepare(t, flag.Arg(1))))
	}
	path, prepared := prepareValidTranscript(t, "session-apply")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestUpgradeInterruptedAfterBackup$", "--", "interrupt-upgrade", path)
	if out, err := cmd.CombinedOutput(); err == nil || ctx.Err() != nil || cmd.ProcessState == nil || cmd.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("expected pre-publication SIGKILL: %v, context: %v, output: %s", err, ctx.Err(), out)
	}
	assertFileBytes(t, path, validV1Transcript())
	assertFileBytes(t, path+".v1.bak", validV1Transcript())
	if err := replaceTranscript(prepared); !errors.Is(err, errBackupExists) {
		t.Fatalf("retry failed to protect existing backup: %v", err)
	}
	assertFileBytes(t, path, validV1Transcript())
	assertFileBytes(t, path+".v1.bak", validV1Transcript())
	if err := os.Remove(path + ".v1.bak"); err != nil {
		t.Fatal(err)
	}
	if err := replaceTranscript(mustPrepare(t, path)); err != nil {
		t.Fatal(err)
	}
	assertV2Replacement(t, path)
	assertFileBytes(t, path+".v1.bak", validV1Transcript())
}

func TestUpgradePreservesMetadata(t *testing.T) {
	path := writeTranscriptFixture(t, t.TempDir(), "session-apply", validV1Transcript(), testNow)
	if err := os.Chmod(path, 0640); err != nil {
		t.Fatal(err)
	}
	value := []byte{0, 255, 1}
	if err := unix.Setxattr(path, "user.history", value, 0); err != nil {
		t.Fatal(err)
	}
	prepared := mustPrepare(t, path)
	if err := replaceTranscript(prepared); err != nil {
		t.Fatal(err)
	}
	assertV2Replacement(t, path)
	for _, name := range []string{path, path + ".v1.bak"} {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		a, b := prepared.original.Sys().(*syscall.Stat_t), info.Sys().(*syscall.Stat_t)
		if a.Uid != b.Uid || a.Gid != b.Gid || info.Mode() != prepared.original.Mode() || !info.ModTime().Equal(prepared.original.ModTime()) {
			t.Errorf("%s: got %d:%d %v %v, want %d:%d %v %v", name, b.Uid, b.Gid, info.Mode(), info.ModTime(), a.Uid, a.Gid, prepared.original.Mode(), prepared.original.ModTime())
		}
		var buf [16]byte
		if n, err := unix.Getxattr(name, "user.history", buf[:]); err != nil || !bytes.Equal(buf[:n], value) {
			t.Errorf("%s: user.history: n=%d err=%v", name, n, err)
		}
	}
}

func TestUpgradeRejectsLinkedHistory(t *testing.T) {
	path := writeTranscriptFixture(t, t.TempDir(), "session-apply", validV1Transcript(), testNow)
	if err := os.Link(path, path+".other"); err != nil {
		t.Fatal(err)
	}
	result, failures, err := upgradeRoot(options{root: path, apply: true})
	if err != nil || len(failures) != 1 || result.errors != 1 || result.upgraded != 0 {
		t.Errorf("linked source: %+v, failures %v, err %v", result, failures, err)
	}
	assertFileBytes(t, path, validV1Transcript())
	assertPathMissing(t, path+".v1.bak")
}
