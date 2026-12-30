// webGate runs a web gate's checks side by side (make test-web's typecheck,
// test and lint): every check runs so one failure does not hide another's
// verdict, verdicts print in a fixed order once all have finished, each with
// its check's wall time, and the exit status is the first nonzero one in that
// order. A failed check's log is replayed and the scratch is kept and named; a
// clean run removes it.
//
// Interrupts (HUP/INT/TERM, exiting 129/130/143): the gate TERMs every running
// check and waits for each, so an interruption waits for the cleanup each check
// owns. A second signal exits at once, with that signal's status, without
// waiting any further; the scratch is then kept and named for whatever the
// unfinished checks left.

package dev

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	baseprocgroup "primeradiant.com/evener/execsupport/procgroup"
	"primeradiant.com/evener/internal/devtool/procgroup"
	"primeradiant.com/evener/internal/devtool/scratch"
)

// frontendDir is where the web checks run, relative to the repository root the
// gates run from.
const frontendDir = "cmd/evener-hub/frontend"

// defaultCheckTimeout is a hang tripwire for one web check, not a performance
// budget: the full vitest suite legitimately takes tens of minutes under load.
const defaultCheckTimeout = 60 * time.Minute

// checkKillGrace is how long a timed-out check gets to exit after its TERM
// before it is KILLed.
const checkKillGrace = 10 * time.Second

// webCheckTimedOutStatus is a timed-out check's verdict status.
const webCheckTimedOutStatus = 124

// guardSpec is how one check is started: the command, the directory it runs in,
// what it adds to the environment, and whether it runs in its own process group.
type guardSpec struct {
	name string
	argv []string
	dir  string
	env  []string
	// group starts the check in its own process group: Terminate then TERMs
	// the whole tree, and anything left in the group when the check exits is
	// killed. For a check run through npm, which exits on TERM without
	// stopping its script's children.
	group bool
}

// guardDirs are the private roots every check's scratch directory holds.
var guardDirs = []string{"home", "tmp", "xdg-config", "xdg-cache", "xdg-state", "vite-cache"}

// guardProcess is one started check.
type guardProcess interface {
	// Wait blocks until the check exits and returns its shell-style status.
	Wait() int
	// Terminate sends the check SIGTERM.
	Terminate()
	// Kill sends the check SIGKILL.
	Kill()
}

// guardLauncher is the gate's only contact with the outside world, so the
// scheduling and interrupt rules can be tested against checks the test drives.
type guardLauncher interface {
	// Start starts spec with its output in log.
	Start(spec guardSpec, log *os.File) (guardProcess, error)
}

// webGate is one run of a gate's checks.
type webGate struct {
	// name prefixes the gate's own diagnostics.
	name string
	// checks are the checks in verdict order; spec says how to start one
	// under its private root.
	checks []string
	spec   func(check, root string) guardSpec

	launcher guardLauncher
	// now is the clock each check's wall time is read from; nil is time.Now.
	now     func() time.Time
	slots   int
	scratch string
	// checkTimeout bounds each check's run. Zero disables it; the web-checks
	// gate sets the default. A check still running at its deadline is TERMed,
	// KILLed after killGrace, and reported as timed out.
	checkTimeout time.Duration
	// killGrace is how long a timed-out check gets to exit after its TERM.
	// Zero means checkKillGrace.
	killGrace time.Duration
	signals   <-chan os.Signal
	stdout    io.Writer
	stderr    io.Writer
}

type guardExit struct {
	index  int
	status int
}

// signalStatus is the shell's exit status for a signal: 128 plus its number.
func signalStatus(sig os.Signal) int {
	if s, ok := sig.(syscall.Signal); ok {
		return 128 + int(s)
	}
	return 1
}

// run runs every check and returns the gate's exit status, plus whether the
// scratch must be kept (a failure, or an interrupt, keeps it).
func (g *webGate) run() (int, bool) {
	if g.now == nil {
		g.now = time.Now
	}
	if g.killGrace <= 0 {
		g.killGrace = checkKillGrace
	}
	specs := make([]guardSpec, len(g.checks))
	for i, check := range g.checks {
		specs[i] = g.spec(check, g.checkRoot(check))
	}

	n := len(g.checks)
	statuses := make([]int, n)
	// started and elapsed are each check's start and wall time; a check that
	// never started has no wall time and its verdict names none.
	started := make([]time.Time, n)
	elapsed := make([]time.Duration, n)
	live := make([]guardProcess, n)
	exits := make(chan guardExit, n)
	timeouts := make(chan int, n)
	timers := make([]*time.Timer, n)
	timedOut := make([]atomic.Bool, n)
	defer func() {
		for _, timer := range timers {
			if timer != nil {
				timer.Stop()
			}
		}
	}()
	next, running, done := 0, 0, 0
	for done < n {
		for running < g.slots && next < n {
			index := next
			next++
			spec, log, err := g.prepare(index, specs[index])
			select {
			case sig := <-g.signals:
				if log != nil {
					_ = log.Close()
				}
				return g.stop(sig, live, exits), true
			default:
			}
			var proc guardProcess
			if err == nil {
				proc, err = g.launcher.Start(spec, log)
			}
			if log != nil {
				_ = log.Close()
			}
			if err != nil {
				_, _ = fmt.Fprintf(g.stderr, "web-%s: %v\n", g.checks[index], err)
				statuses[index] = 1
				done++
				continue
			}
			started[index] = g.now()
			live[index] = proc
			running++
			go func() { exits <- guardExit{index, proc.Wait()} }()
			if g.checkTimeout > 0 {
				// TERM and the grace KILL run from the timer, not the gate's
				// select: an interrupt replaces that select with stop's wait,
				// and a wedged check must still reach its deadline there.
				timers[index] = time.AfterFunc(g.checkTimeout, func() {
					// Latch before TERM: the check may exit on that signal
					// and its exit event may reach the gate before the
					// timeout event does.
					timedOut[index].Store(true)
					proc.Terminate()
					time.AfterFunc(g.killGrace, proc.Kill)
					timeouts <- index
				})
			}
		}
		if done == n {
			break
		}
		select {
		case exit := <-exits:
			statuses[exit.index] = exit.status
			elapsed[exit.index] = g.now().Sub(started[exit.index])
			live[exit.index] = nil
			if timers[exit.index] != nil {
				timers[exit.index].Stop()
			}
			if timedOut[exit.index].Load() {
				statuses[exit.index] = webCheckTimedOutStatus
			}
			running--
			done++
		case index := <-timeouts:
			if live[index] == nil {
				continue
			}
			timedOut[index].Store(true)
		case sig := <-g.signals:
			return g.stop(sig, live, exits), true
		}
	}

	status := 0
	for i, check := range g.checks {
		wallTime := ""
		if !started[i].IsZero() {
			wallTime = fmt.Sprintf(", %.1fs", elapsed[i].Seconds())
		}
		switch {
		case statuses[i] == 0:
			_, _ = fmt.Fprintf(g.stdout, "PASS  web-%s (%.1fs)\n", check, elapsed[i].Seconds())
			continue
		case timedOut[i].Load():
			_, _ = fmt.Fprintf(g.stderr, "FAIL  web-%s (timed out after %s%s)\n", check, g.checkTimeout, wallTime)
			g.replay(filepath.Join(g.scratch, check+".log"))
		default:
			_, _ = fmt.Fprintf(g.stderr, "FAIL  web-%s (exit %d%s)\n", check, statuses[i], wallTime)
			g.replay(filepath.Join(g.scratch, check+".log"))
		}
		if status == 0 {
			status = statuses[i]
		}
	}
	// An interrupt that landed after the last check finished, while the
	// verdicts printed, still makes this an interrupted run: its status, and
	// the evidence kept rather than removed.
	select {
	case sig := <-g.signals:
		return signalStatus(latestSignal(sig, g.signals)), true
	default:
	}
	return status, status != 0
}

// checkRoot is check's scratch directory. An npm script's name can hold a
// colon, and Vite refuses to serve files from a path with one.
func (g *webGate) checkRoot(check string) string {
	return filepath.Join(g.scratch, strings.ReplaceAll(check, ":", "-"))
}

// prepare makes check index's private roots and its log file.
func (g *webGate) prepare(index int, spec guardSpec) (guardSpec, *os.File, error) {
	check := g.checks[index]
	root := g.checkRoot(check)
	for _, dir := range guardDirs {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			return guardSpec{}, nil, err
		}
	}
	log, err := os.Create(filepath.Join(g.scratch, check+".log"))
	if err != nil {
		return guardSpec{}, nil, err
	}
	return spec, log, nil
}

// stop handles an interrupt: TERM every running check, then wait for them all,
// unless a second signal says to stop waiting; the gate then exits with that
// signal's status.
func (g *webGate) stop(sig os.Signal, live []guardProcess, exits <-chan guardExit) int {
	waiting := 0
	for _, proc := range live {
		if proc == nil {
			continue
		}
		waiting++
		proc.Terminate()
	}
	for waiting > 0 {
		select {
		case exit := <-exits:
			live[exit.index] = nil
			waiting--
		case again := <-g.signals:
			return signalStatus(again)
		}
	}
	return signalStatus(latestSignal(sig, g.signals))
}

// latestSignal is sig, or a second signal already waiting in signals: when a
// wait's last event and a second interrupt are ready together, select may take
// either, and the second interrupt's status must still win.
func latestSignal(sig os.Signal, signals <-chan os.Signal) os.Signal {
	select {
	case again := <-signals:
		return again
	default:
		return sig
	}
}

func (g *webGate) replay(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		_, _ = fmt.Fprintf(g.stderr, "%s: %v\n", g.name, err)
		return
	}
	_, _ = g.stdout.Write(data)
}

// runWebGate runs gate in a fresh scratch named after scratchPrefix, with the
// process's HUP/INT/TERM delivered to it, and returns its exit status. The
// scratch is removed after a clean run and kept and named otherwise.
func runWebGate(gate *webGate, scratchPrefix string) int {
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)

	dir, err := scratch.Acquire(scratchPrefix, os.Stderr)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "%s: %v\n", gate.name, err)
		return 1
	}
	gate.launcher = execGuardLauncher{}
	gate.scratch = dir.Path()
	gate.signals = signals
	gate.stdout, gate.stderr = os.Stdout, os.Stderr
	status, keep := gate.run()
	if keep {
		dir.KeepOnFailure()
	}
	dir.Release()
	return status
}

// groupDrainGrace is how long a grouped check's leftovers get, once its leader
// has exited, to wind down on a TERM before they are KILLed.
const groupDrainGrace = 5 * time.Second

// execGuardLauncher starts the real checks.
type execGuardLauncher struct{}

func (execGuardLauncher) Start(spec guardSpec, log *os.File) (guardProcess, error) {
	cmd := exec.CommandContext(context.Background(), spec.argv[0], spec.argv[1:]...)
	cmd.Dir = spec.dir
	cmd.Env = append(os.Environ(), spec.env...)
	cmd.Stdout, cmd.Stderr = log, log
	start := cmd.Start
	if spec.group {
		start = func() error { return procgroup.Start(cmd) }
	}
	if err := start(); err != nil {
		return nil, err
	}
	return &execGuard{cmd: cmd, group: spec.group, reaped: make(chan struct{})}, nil
}

type execGuard struct {
	cmd    *exec.Cmd
	group  bool
	reaped chan struct{}
}

func (p *execGuard) Wait() int {
	_ = p.cmd.Wait()
	close(p.reaped)
	if p.group {
		p.drainGroup()
	}
	return procgroup.ExitCode(p.cmd.ProcessState)
}

// drainGroup stops whatever a grouped check left behind once its leader has
// exited (drainProcessGroup).
func (p *execGuard) drainGroup() { drainProcessGroup(p.cmd.Process.Pid, groupDrainGrace) }

// drainProcessGroup stops whatever a process group's leader left behind once
// the leader has exited: a TERM, then up to grace for the group to empty, then
// a KILL for anything still there. After an interrupt the group already has
// its TERM, and this is what waits for the tree (vitest and its workers, say)
// to act on it rather than killing it the moment npm exits. Nothing announces
// an empty group, so it is polled.
func drainProcessGroup(pgid int, grace time.Duration) {
	if !groupAlive(pgid) {
		return
	}
	procgroup.Terminate(pgid)
	deadline := time.Now().Add(grace)
	for groupAlive(pgid) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	// Only a group still there is KILLed: once it has emptied, its id is free
	// for another process group to take.
	if groupAlive(pgid) {
		baseprocgroup.KillGroupAfterReap(pgid)
	}
}

// Terminate TERMs the check: through its pidfd-backed process handle, which
// refuses a reaped process, or, for a grouped check, its whole process group.
// A group is signalled by id, so one whose leader is already reaped is left
// alone, as procgroup.Stop does: the id may name another group by now.
func (p *execGuard) Terminate() {
	if !p.group {
		_ = p.cmd.Process.Signal(syscall.SIGTERM)
		return
	}
	select {
	case <-p.reaped:
	default:
		procgroup.Terminate(p.cmd.Process.Pid)
	}
}

// Kill KILLs the check: through its pidfd-backed process handle, which refuses
// a reaped process, or, for a grouped check, its whole process group.
func (p *execGuard) Kill() {
	if !p.group {
		_ = p.cmd.Process.Kill()
		return
	}
	select {
	case <-p.reaped:
	default:
		procgroup.Kill(p.cmd.Process.Pid)
	}
}
