//go:build darwin || linux

package daemonprocess

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/rendezvous"
)

func TestMain(m *testing.M) {
	if os.Getenv("EVENER_DAEMONPROCESS_HELPER") == "1" {
		if os.Args[1] == "livelock" {
			release, applied, err := schema.AcquireSessionLivelock(os.Args[2], os.Args[3])
			if err != nil || !applied {
				os.Exit(3)
			}
			if os.Args[4] == "unlocked" {
				release()
			}
			_, _ = os.Stdout.Write([]byte{1})
			_, _ = io.Copy(io.Discard, os.Stdin)
			release()
			os.Exit(0)
		}
		file, err := os.OpenFile(os.Args[2], os.O_RDWR, 0)
		if err != nil {
			os.Exit(2)
		}
		if os.Args[3] != "unlocked" {
			lock := unix.LOCK_EX
			if os.Args[3] == "shared" {
				lock = unix.LOCK_SH
			}
			if unix.Flock(int(file.Fd()), lock) != nil {
				os.Exit(3)
			}
		}
		if os.Args[3] == "released" {
			if unix.Flock(int(file.Fd()), unix.LOCK_UN) != nil {
				os.Exit(4)
			}
		}
		_, _ = os.Stdout.Write([]byte{1})
		_, _ = io.Copy(io.Discard, os.Stdin)
		_ = file.Close()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestIdentifyDialAcceptsEitherOwnerProof(t *testing.T) {
	cases := []struct {
		name     string
		command  string
		lock     func(*testing.T, string, string) (Target, *exec.Cmd)
		accepted bool
	}{
		{name: "native API log", command: "serve", lock: func(t *testing.T, _ string, command string) (Target, *exec.Cmd) {
			return startOwnerChild(t, "locked", schema.SessionAPILogPath, command)
		}, accepted: true},
		{name: "livelock with serve command", command: "serve", lock: func(t *testing.T, sessionID, command string) (Target, *exec.Cmd) {
			return startLivelockChild(t, sessionID, "locked", command)
		}, accepted: true},
		{name: "livelock without serve command", command: "harness", lock: func(t *testing.T, sessionID, command string) (Target, *exec.Cmd) {
			return startLivelockChild(t, sessionID, "locked", command)
		}, accepted: true},
		{name: "API log without serve command", command: "harness", lock: func(t *testing.T, _ string, command string) (Target, *exec.Cmd) {
			return startOwnerChild(t, "locked", schema.SessionAPILogPath, command)
		}},
		{name: "other session livelock", command: "serve", lock: func(t *testing.T, _ string, command string) (Target, *exec.Cmd) {
			return startLivelockChild(t, "other", "locked", command)
		}},
		{name: "unlocked livelock", command: "serve", lock: func(t *testing.T, sessionID, command string) (Target, *exec.Cmd) {
			return startLivelockChild(t, sessionID, "unlocked", command)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target, _ := tc.lock(t, "session", tc.command)
			got := IdentifyDial(dialEntry(target))
			if (got == IdentityOwner) != tc.accepted {
				t.Fatalf("IdentifyDial = %v, want accepted=%v", got, tc.accepted)
			}
		})
	}
}

func TestInspectAbsentProofFilesReportNotHeld(t *testing.T) {
	dir := t.TempDir()
	base := Target{PID: os.Getpid(), SessionID: "session", StateDir: dir}
	h, err := nativeBind(base.PID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.close() }()
	for _, tc := range []struct {
		name      string
		proofPath string
	}{
		{name: "API log"},
		{name: "livelock", proofPath: schema.SessionLivelockPath(dir, "session")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := base
			target.proofPath = tc.proofPath
			facts, err := h.inspect(target)
			if err != nil {
				t.Fatalf("inspect with absent proof file: %v", err)
			}
			if facts.ownsLog {
				t.Fatal("absent proof file reported as held")
			}
		})
	}
}

func dialEntry(target Target) rendezvous.Entry {
	return rendezvous.Entry{
		PID:       target.PID,
		SessionID: target.SessionID,
		StateDir:  target.StateDir,
		StartedAt: target.StartedAt,
	}
}

func TestIdentifyDialRefusesOwnProcess(t *testing.T) {
	dir := t.TempDir()
	release, applied, err := schema.AcquireSessionLivelock(dir, "session")
	if err != nil || !applied {
		t.Fatalf("acquire own livelock: applied=%v err=%v", applied, err)
	}
	defer release()
	entry := rendezvous.Entry{
		PID:       os.Getpid(),
		SessionID: "session",
		StateDir:  dir,
		StartedAt: fixtureRendezvousTime(t, Target{PID: os.Getpid(), SessionID: "session", StateDir: dir}),
	}
	if got := IdentifyDial(entry); got == IdentityOwner {
		t.Fatal("dial proof accepted the hub's own process")
	}
}

func TestControllerRejectsLivelockOnlyOwner(t *testing.T) {
	target, _ := startOwnerChild(t, "locked", schema.SessionLivelockPath, "harness")
	if process, err := NewController().Open(target); err == nil {
		_ = process.Close()
		t.Fatal("force-stop accepted a livelock-only owner")
	}
}

func TestNativeControllerKillsOnlyOwnedChild(t *testing.T) {
	for _, mode := range []string{"locked", "unlocked", "released"} {
		t.Run(mode, func(t *testing.T) {
			target, cmd := startNativeChild(t, mode)
			p, err := NewController().Open(target)
			if mode != "locked" {
				if err == nil {
					_ = p.Close()
					t.Fatal("accepted child without current lock")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if err := p.Wait(ctx); err == nil {
				t.Fatal("live child declared exited")
			}
			if err := p.Kill(); err != nil {
				t.Fatal(err)
			}
			ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := p.Wait(ctx); err != nil {
				t.Fatal(err)
			}
			if err := p.Kill(); err != nil {
				t.Fatal(err)
			}
			_ = cmd
		})
	}
}

func TestNativeControllerRefusesReplacedLog(t *testing.T) {
	target, _ := startNativeChild(t, "locked")
	path := filepath.Join(target.StateDir, "sessions", target.SessionID+".api.jsonl")
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	p, err := NewController().Open(target)
	if err == nil {
		_ = p.Close()
		t.Fatal("accepted a different API-log inode")
	}
}

// A daemon that has committed retirement releases its session API log and
// then exits; the hub waits on exactly that process. The "released" child is
// that state: it took the log lock and dropped it, and is still running.
func TestNativeControllerConfirmsRetiringOwnerExitAfterLogRelease(t *testing.T) {
	target, cmd := startNativeChild(t, "released")
	target.Retiring = true
	p, err := NewController().Open(target)
	if err != nil {
		t.Fatalf("Open refused the retiring owner after its log release: %v", err)
	}
	defer p.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.Wait(ctx); err == nil {
		t.Fatal("live child declared exited")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.Wait(ctx); err != nil {
		t.Fatalf("retiring owner's exit not confirmed: %v", err)
	}
}

func startNativeChild(t *testing.T, mode string) (Target, *exec.Cmd) {
	return startOwnerChild(t, mode, schema.SessionAPILogPath, "serve")
}

func startLivelockChild(t *testing.T, sessionID, mode, command string) (Target, *exec.Cmd) {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "livelock", dir, sessionID, mode, command)
	cmd.Env = append(os.Environ(), "EVENER_DAEMONPROCESS_HELPER=1")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close(); _ = cmd.Wait() })
	var ready [1]byte
	if _, err := io.ReadFull(out, ready[:]); err != nil {
		t.Fatal(err)
	}
	target := Target{PID: cmd.Process.Pid, SessionID: "session", StateDir: dir}
	target.StartedAt = fixtureRendezvousTime(t, target)
	return target, cmd
}

// startOwnerChild starts a child holding ownerPath's lock and returns a
// target for it. command is the child's argv[1].
func startOwnerChild(t *testing.T, mode string, ownerPath func(string, string) string, command string) (Target, *exec.Cmd) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sessions"), 0700); err != nil {
		t.Fatal(err)
	}
	path := ownerPath(dir, "session")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], command, path, mode)
	cmd.Env = append(os.Environ(), "EVENER_DAEMONPROCESS_HELPER=1")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close(); _ = cmd.Wait() })
	var ready [1]byte
	if _, err := io.ReadFull(out, ready[:]); err != nil {
		t.Fatal(err)
	}
	target := Target{PID: cmd.Process.Pid, SessionID: "session", StateDir: dir}
	target.StartedAt = fixtureRendezvousTime(t, target)
	return target, cmd
}
