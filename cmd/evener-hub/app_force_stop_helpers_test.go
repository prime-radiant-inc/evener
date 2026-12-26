package hub

import (
	"context"
	"io"
	"os/exec"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/rendezvous"
)

type forceStopControllerFunc func(daemonprocess.Target) (daemonprocess.Process, error)

func (f forceStopControllerFunc) Open(target daemonprocess.Target) (daemonprocess.Process, error) {
	return f(target)
}

type forceStopProcess struct {
	events           *[]string
	killErr, waitErr error
	onWait           func()
}

func (p *forceStopProcess) Kill() error { *p.events = append(*p.events, "kill"); return p.killErr }
func (p *forceStopProcess) Wait(context.Context) error {
	*p.events = append(*p.events, "wait")
	if p.onWait != nil {
		p.onWait()
	}
	return p.waitErr
}
func (p *forceStopProcess) Close() error { *p.events = append(*p.events, "close"); return nil }

type waitingForceStopProcess struct {
	entered, release chan struct{}
	confirmed        atomic.Bool
}

func (p *waitingForceStopProcess) Kill() error { return nil }
func (p *waitingForceStopProcess) Wait(ctx context.Context) error {
	close(p.entered)
	select {
	case <-p.release:
		p.confirmed.Store(true)
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (p *waitingForceStopProcess) Close() error { return nil }

type forceStopProberFunc func(rendezvous.Entry) hubcore.ProbeResult

func (f forceStopProberFunc) Probe(entry rendezvous.Entry) hubcore.ProbeResult { return f(entry) }

// beginForceStopRecoveryForTest starts a force-stop fence over aliases and
// persists sessionID as the recovery target, leaving the fence held for the
// caller to confirm exit and finish. Callers keep their own order around the
// persisted recovery obligation.
func beginForceStopRecoveryForTest(t *testing.T, locks *hubcore.ResumeLocks, aliases []string, sessionID string) *hubcore.ForceStopFence {
	t.Helper()
	finish := locks.BeginForceStop(aliases)
	if _, err := locks.PersistForceStop(aliases, sessionID, daemonprocess.Target{}); err != nil {
		t.Fatal(err)
	}
	return finish
}

type fixtureExitProcess struct {
	input   io.Closer
	command *exec.Cmd
}

func (p *fixtureExitProcess) Kill() error                { return p.input.Close() }
func (p *fixtureExitProcess) Wait(context.Context) error { return p.command.Wait() }
func (p *fixtureExitProcess) Close() error               { return nil }

// exitedPID is the PID of a fixture process that has already exited: a
// rendezvous file naming it is a crashed daemon's on any host. A fixed number
// is dead on one machine and somebody's live process on another - on a
// GitHub runner it was - and the roster probes the file's PID against the
// real process table.
func exitedPID(t *testing.T) int {
	t.Helper()
	command := exec.CommandContext(t.Context(), "cat")
	input, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	process := &fixtureExitProcess{input: input, command: command}
	if err := process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := process.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	return command.Process.Pid
}
