//go:build unix

package main

import (
	"bytes"
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener/internal/rvreg"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

// acpServeHarness owns the isolated host state an ACP serve test runs over.
// The harness configures the process environment, temporary directories, test
// context and diagnostics sink; each launch starts one in-process serve worker.
type acpServeHarness struct {
	t        *testing.T
	root     string
	exe      string
	wd       string
	state    string
	run      string
	ctx      context.Context
	cancel   context.CancelFunc
	diag     *bytes.Buffer
	depsHook func(serveDeps) serveDeps
}

func newACPServeHarness(t *testing.T) *acpServeHarness {
	t.Helper()
	root := isolateServeEnv(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
	t.Cleanup(cancel)
	return &acpServeHarness{
		t:      t,
		root:   root,
		exe:    exe,
		wd:     testfs.CanonicalTempDir(t),
		state:  t.TempDir(),
		run:    t.TempDir(),
		ctx:    ctx,
		cancel: cancel,
	}
}

// depsFor builds the serve dependencies one launch uses and records their
// diagnostic output on the harness.
func (h *acpServeHarness) depsFor(life context.Context, stop context.CancelFunc) serveDeps {
	deps, diagnostic := serveTestDeps(life, stop)
	h.diag = diagnostic
	if h.depsHook != nil {
		deps = h.depsHook(deps)
	}
	return deps
}

// acpServeProcess is one in-process serve worker launched by the harness. Its
// daemon tracks the serve goroutine and its rendezvous entry; published carries
// the entry as soon as registration succeeds.
type acpServeProcess struct {
	h          *acpServeHarness
	daemon     *serveTestDaemon
	life       context.Context
	stop       context.CancelFunc
	diag       *bytes.Buffer
	published  chan rendezvous.Entry
	client     *appwire.Client
	stopClient context.CancelFunc
}

// launch starts one serve process without waiting for registration. The
// caller may configure the dependencies before the process starts.
func (h *acpServeHarness) launch(t *testing.T, extra []string, configure func(*serveDeps)) *acpServeProcess {
	t.Helper()
	life, stop := context.WithCancel(t.Context())
	t.Cleanup(stop)
	deps := h.depsFor(life, stop)
	if configure != nil {
		configure(&deps)
	}
	published := make(chan rendezvous.Entry, 1)
	register := deps.register
	deps.register = func(r *rvreg.Registration, dir string, entry rendezvous.Entry) error {
		if err := register(r, dir, entry); err != nil {
			return err
		}
		published <- entry
		return nil
	}
	args := append([]string{"--addr", "127.0.0.1:0", "--dir", h.wd, "--state-dir", h.state, "--run-dir", h.run}, extra...)
	daemon := newServeTestDaemon(t, func() error { return runServeWithDeps(args, deps) })
	return &acpServeProcess{
		h:         h,
		daemon:    daemon,
		life:      life,
		stop:      stop,
		diag:      h.diag,
		published: published,
	}
}

// start launches one serve process and waits for its rendezvous entry on the
// harness deadline.
func (h *acpServeHarness) start(t *testing.T, extra []string, configure func(*serveDeps)) *acpServeProcess {
	t.Helper()
	return h.startOn(t, h.ctx, extra, configure)
}

// startOn launches one serve process and waits for registration on ctx.
func (h *acpServeHarness) startOn(t *testing.T, ctx context.Context, extra []string, configure func(*serveDeps)) *acpServeProcess {
	t.Helper()
	p := h.launch(t, extra, configure)
	select {
	case err := <-p.daemon.done:
		p.stop()
		t.Fatalf("serve exited before discovery: %v", err)
	case entry := <-p.published:
		p.daemon.entry = entry
	case <-ctx.Done():
		p.stop()
		t.Fatal(ctx.Err())
	}
	return p
}

// dialACPServeOwner opens an initialized AppWire client to entry, starting the
// client on clientCtx and initializing it on ctx under name.
func dialACPServeOwner(t *testing.T, ctx context.Context, entry rendezvous.Entry, clientCtx context.Context, name string) (*appwire.Client, appwire.InitializeResponse) {
	t.Helper()
	transport, err := dialServeEntry(ctx, entry)
	if err != nil {
		t.Fatal(err)
	}
	client := appwire.NewClient(transport)
	client.Start(clientCtx)
	initialized, err := client.Initialize(ctx, appwire.InitializeParams{ClientInfo: appwire.ClientInfo{Name: name, Version: "1"}})
	if err != nil {
		client.Close()
		t.Fatal(err)
	}
	return client, initialized
}

// connect dials the process owner and remembers the client for closeOwner.
// separateCtx gives the client its own cancellation subtree, as the MCP
// fixture's client needs to outlive a shutdown reply.
func (p *acpServeProcess) connect(t *testing.T, name string, separateCtx bool) (*appwire.Client, appwire.InitializeResponse) {
	t.Helper()
	clientCtx := p.h.ctx
	if separateCtx {
		clientCtx, p.stopClient = context.WithCancel(p.h.ctx)
	}
	client, initialized := dialACPServeOwner(t, p.h.ctx, p.daemon.entry, clientCtx, name)
	p.client = client
	return client, initialized
}

// shutdown asks a live process to stop over thread/shutdown. It does nothing
// when the process already exited or its signal context was already canceled.
func (p *acpServeProcess) shutdown(ctx context.Context) error {
	select {
	case <-p.daemon.exited:
		return nil
	default:
	}
	if p.life.Err() != nil {
		return nil
	}
	return shutdownServeTestDaemon(ctx, p.daemon.entry)
}

// shutdownOwner requests shutdown through thread/shutdown and reports a failed
// request on the test, falling back to the signal stop so the worker still
// exits after a failed reply.
func (p *acpServeProcess) shutdownOwner(ctx context.Context) {
	err := p.shutdown(ctx)
	if err != nil {
		p.h.t.Errorf("thread/shutdown: %v", err)
		p.stop()
	}
}

// shutdownOwnerFunc returns the once-only stop callback that ported tests pass
// to stopWorker: it requests shutdown over thread/shutdown and waits for the
// worker exit to be observed by the caller.
func (p *acpServeProcess) shutdownOwnerFunc() context.CancelFunc {
	return sync.OnceFunc(func() {
		p.shutdownOwner(p.h.ctx)
	})
}

// closeOwner closes the process client, requests shutdown, and waits on the
// worker exit with the same deadline the hand-written owner closures used.
func (p *acpServeProcess) closeOwner(afterExit func()) func() {
	t := p.h.t
	return sync.OnceFunc(func() {
		if p.stopClient != nil {
			p.stopClient()
		}
		if p.client != nil {
			_ = p.client.Close()
		}
		p.shutdownOwner(p.h.ctx)
		select {
		case err := <-p.daemon.done:
			if err != nil {
				t.Errorf("worker shutdown: %v", err)
			}
			if afterExit != nil {
				afterExit()
			}
		case <-time.After(testwait.Budget(t)):
			t.Error("owner did not shut down")
		}
	})
}
