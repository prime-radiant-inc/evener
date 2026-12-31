//go:build linux || darwin

package daemonprocess

import (
	"context"
	"debug/buildinfo"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/envvars"
)

func TestTranscriptCensusIncomplete(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := TranscriptCensus(ctx); !errors.Is(err, context.Canceled) || got != nil {
		t.Fatalf("canceled census: %d candidates, %v", len(got), err)
	}
	child, _ := startNativeChild(t, "locked")
	for _, pids := range [][]int{nil, {child.PID, -1}, {child.PID, child.PID}} {
		if got, err := transcriptCensus(t.Context(), pids, child.PID); err == nil || got != nil {
			t.Fatalf("accepted incomplete process list: %d candidates, %v", len(got), err)
		}
	}
	other, _ := startNativeChild(t, "unlocked")
	got, err := transcriptCensus(t.Context(), []int{child.PID, other.PID}, child.PID)
	if err != nil || len(got) != 0 {
		t.Fatalf("same running image: %d candidates, %v", len(got), err)
	}
}

// Build a standalone CLI image so its Go command path, file identity and log
// lock are real. Its basename and argv[0] deliberately carry no authority.
func TestTranscriptCensusGeneration(t *testing.T) {
	dir := t.TempDir()
	for name, data := range map[string]string{
		"go.mod": "module primeradiant.com/evener\n\ngo 1.20\n",
		"cmd/evener/main.go": `package main
import ("os"; "syscall"; "runtime")
func main() {
	f, err := os.OpenFile(os.Args[1], os.O_CREATE|os.O_RDWR, 0600)
	if err != nil || syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil { os.Exit(1) }
	os.Stdout.Write([]byte{1})
	if _, err := os.Stdin.Read(make([]byte, 1)); err != nil { return }
	runtime.KeepAlive(f)
	if syscall.Exec("/bin/cat", []string{"evener"}, os.Environ()) != nil { os.Exit(2) }
}`,
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	exe := filepath.Join(dir, "other")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", exe, "./cmd/evener")
	build.Dir = dir
	build.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOTOOLCHAIN=local")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build fixture: %v\n%s", err, out)
	}
	home := t.TempDir()
	t.Setenv(envvars.Home.Name, home)
	t.Setenv(envvars.XDGStateHome.Name, "relative")
	before := time.Now()
	current, _ := startNativeChild(t, "locked")
	after := time.Now()
	t.Setenv(envvars.XDGStateHome.Name, dir)
	log := schema.SessionAPILogPath(dir, "session")
	if err := os.MkdirAll(filepath.Dir(log), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, log, "--resume", "session")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = in.Close()
		if cmd.ProcessState == nil {
			_ = cmd.Wait()
		}
	})
	var ready [1]byte
	if _, err := io.ReadFull(out, ready[:]); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	census := func(self, other int) *TranscriptProcess {
		t.Helper()
		got, err := transcriptCensus(t.Context(), []int{self, other}, self)
		if err != nil || len(got) != 1 || got[0].PID() != other {
			t.Fatalf("census: %d candidates, %v", len(got), err)
		}
		t.Cleanup(func() { _ = got[0].Close() })
		return got[0]
	}
	unknown := census(pid, current.PID)
	if unknown.IsCLI() {
		t.Fatal("unclassified command identified as CLI")
	}
	if root, err := unknown.StateRoot(); err != nil || root != filepath.Join(home, ".local", "state", "evener") {
		t.Fatalf("child home fallback failed: %v", err)
	}
	// Linux boot time is truncated to seconds and start ticks to 10ms.
	started, err := unknown.StartTime()
	if err != nil || started.Before(before.Add(-1010*time.Millisecond)) || started.After(after) {
		t.Fatalf("native child start: %v, %v", started, err)
	}
	matched := false
	if err := unknown.InspectLaunch(func(argv []string) {
		matched = len(argv) == 4 && argv[1] == "serve" && argv[3] == "locked"
	}); err != nil || !matched {
		t.Fatalf("unclassified launch: %v", err)
	}
	if err := unknown.InspectArgs(func([]string) { t.Fatal("inspected an unrecognized command") }); err == nil {
		t.Fatal("accepted unrecognized command")
	}
	p := census(current.PID, pid)
	// Give the small fixture the same constraint as a release CLI: room
	// for one set of symbol tables, plus headers and load commands.
	if !p.IsCLI() {
		t.Fatal("unrecognized CLI image")
	}
	if root, err := p.StateRoot(); err != nil || root != filepath.Join(dir, "evener") {
		t.Fatalf("child state override failed: %v", err)
	}
	const limit = 8 << 20
	probe := &transcriptReader{t.Context(), p.cli, limit}
	if _, err := buildinfo.Read(probe); err != nil {
		t.Fatal(err)
	}
	budget := limit - probe.left + 64<<10
	if got := transcriptClassify(&transcriptReader{t.Context(), p.cli, budget}, p.image); got != transcriptCLI {
		t.Fatalf("CLI classified as %d with %d bytes available", got, budget)
	}
	if gone, err := p.Exited(); gone || err != nil {
		t.Fatalf("live child exit: %v, %v", gone, err)
	}
	resolve := func(argv []string) (string, string) {
		if len(argv) != 4 || argv[1] != log || argv[2] != "--resume" || argv[3] != "session" {
			t.Fatal("incomplete argument vector")
		}
		return dir, argv[3]
	}
	if ok, err := p.OwnsSession(resolve); err != nil || !ok {
		t.Fatalf("locked log: %v, %v", ok, err)
	}
	if ok, err := p.OwnsSession(func([]string) (string, string) { return "", "" }); err != nil || ok {
		t.Fatalf("declined resolution: %v, %v", ok, err)
	}
	if err := os.Rename(log, log+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(log, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if ok, err := p.OwnsSession(resolve); err != nil || ok {
		t.Fatalf("replaced log: %v, %v", ok, err)
	}
	if err := p.InspectArgs(func(argv []string) { resolve(argv) }); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(exe, exe+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/bin/cat", exe); err != nil {
		t.Fatal(err)
	}
	replaced := census(current.PID, pid)
	if err := replaced.InspectLaunch(func(argv []string) { resolve(argv) }); err != nil {
		t.Fatal(err)
	}
	execed := false
	err = p.InspectArgs(func([]string) {
		if _, err := in.Write([]byte{1, 2}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(out, ready[:]); err != nil || ready[0] != 2 {
			t.Fatalf("exec handshake: %v", err)
		}
		execed = true
	})
	if !execed || err == nil {
		t.Fatal("did not invalidate inspection across exec")
	}
	if started, err := replaced.StartTime(); err == nil || !started.IsZero() {
		t.Fatal("accepted start time across exec")
	}
	if root, err := replaced.StateRoot(); err == nil || root != "" {
		t.Fatal("accepted state root across exec")
	}
	if err := replaced.InspectLaunch(func([]string) { t.Fatal("observed replacement launch") }); err == nil {
		t.Fatal("accepted replacement launch")
	}
	if err := p.InspectArgs(func([]string) { t.Fatal("observed replacement argv") }); err == nil {
		t.Fatal("accepted changed image")
	}
	got, err := transcriptCensus(t.Context(), []int{current.PID, pid}, current.PID)
	if err != nil || len(got) != 0 {
		t.Fatalf("native non-Go command: %d candidates, %v", len(got), err)
	}
	_ = in.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if gone, err := p.Exited(); err != nil || !gone {
		t.Fatalf("reaped child exit: %v, %v", gone, err)
	}
}
