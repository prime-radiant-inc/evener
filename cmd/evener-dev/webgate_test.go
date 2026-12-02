package dev

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"testing"
	"time"
)

// tripwire bounds a wait that should end at once; it only stops a broken gate
// from hanging the test.
const tripwire = 10 * time.Second // TRIPWIRE

// fakeGuard is a started check whose exit the test decides.
type fakeGuard struct {
	name        string
	exit        chan int
	termOnce    sync.Once
	terminated  chan struct{}
	killOnce    sync.Once
	killed      chan struct{}
	onTerminate func()
}

func (g *fakeGuard) Wait() int { return <-g.exit }

func (g *fakeGuard) Terminate() {
	g.termOnce.Do(func() {
		close(g.terminated)
		if g.onTerminate != nil {
			g.onTerminate()
		}
	})
}

func (g *fakeGuard) Kill() { g.killOnce.Do(func() { close(g.killed) }) }

// fakeLauncher starts fakeGuards and records what the gate asked of it.
type fakeLauncher struct {
	mu            sync.Mutex
	guards        map[string]*fakeGuard
	specs         map[string]guardSpec
	started       chan string
	output        map[string]string
	terminateExit map[string]int
	buildStatus   int
	buildOutput   string
	built         bool
	startErr      error
	homeEnv       []string
	homeFailure   string
}

func newFakeLauncher() *fakeLauncher {
	return &fakeLauncher{
		guards:        map[string]*fakeGuard{},
		specs:         map[string]guardSpec{},
		started:       make(chan string, 16),
		output:        map[string]string{},
		homeEnv:       []string{"HOME=/private-go-home"},
		terminateExit: map[string]int{},
	}
}

func (l *fakeLauncher) BuildFrontend(_ context.Context, log io.Writer) int {
	l.mu.Lock()
	l.built = true
	l.mu.Unlock()
	_, _ = io.WriteString(log, l.buildOutput)
	return l.buildStatus
}

func (l *fakeLauncher) PrivateGoHome(_ string, log io.Writer) ([]string, error) {
	if l.homeFailure != "" {
		_, _ = io.WriteString(log, l.homeFailure)
		return nil, errors.New("exit status 1")
	}
	return l.homeEnv, nil
}

func (l *fakeLauncher) Start(spec guardSpec, log *os.File) (guardProcess, error) {
	if l.startErr != nil {
		return nil, l.startErr
	}
	g := &fakeGuard{
		name:       spec.name,
		exit:       make(chan int, 1),
		terminated: make(chan struct{}),
		killed:     make(chan struct{}),
	}
	if status, ok := l.terminateExit[spec.name]; ok {
		g.onTerminate = func() { g.exit <- status }
	}
	l.mu.Lock()
	l.guards[spec.name] = g
	l.specs[spec.name] = spec
	out := l.output[spec.name]
	l.mu.Unlock()
	_, _ = log.WriteString(out)
	l.started <- spec.name
	return g, nil
}

func (l *fakeLauncher) guard(name string) *fakeGuard {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.guards[name]
}

func (l *fakeLauncher) awaitStart(t *testing.T) *fakeGuard {
	t.Helper()
	select {
	case name := <-l.started:
		return l.guard(name)
	case <-time.After(tripwire):
		t.Fatal("no check started")
		return nil
	}
}

func (l *fakeLauncher) assertNoStart(t *testing.T, why string) {
	t.Helper()
	select {
	case name := <-l.started:
		t.Fatalf("%s started while %s", name, why)
	default:
	}
}

type gateResult struct {
	status int
	keep   bool
}

type testGate struct {
	gate    *webGate
	signals chan os.Signal
	stdout  bytes.Buffer
	stderr  bytes.Buffer
	result  chan gateResult
}

func stoppedClock() func() time.Time {
	stopped := time.Now()
	return func() time.Time { return stopped }
}

func startGate(t *testing.T, gate *webGate, launcher guardLauncher, signals chan os.Signal) *testGate {
	t.Helper()
	tg := &testGate{gate: gate, signals: signals, result: make(chan gateResult, 1)}
	gate.launcher = launcher
	gate.scratch = t.TempDir()
	gate.signals = signals
	gate.stdout, gate.stderr = &tg.stdout, &tg.stderr
	go func() {
		status, keep := tg.gate.run()
		tg.result <- gateResult{status, keep}
	}()
	return tg
}

func (tg *testGate) await(t *testing.T) gateResult {
	t.Helper()
	select {
	case r := <-tg.result:
		return r
	case <-time.After(tripwire):
		t.Fatal("the gate did not finish")
		return gateResult{}
	}
}
