package main

import (
	"context"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/rendezvous"
)

// serveTestDaemon is a native serve process running in-process for a test. The
// goroutine running start delivers its result on done once the process exits;
// entry is the rendezvous entry the daemon registered.
type serveTestDaemon struct {
	t      *testing.T
	done   chan error
	exited chan struct{}
	entry  rendezvous.Entry
}

// startServeTestDaemon starts start in the background and waits for the daemon
// to register its rendezvous entry in runDir.
func startServeTestDaemon(t *testing.T, runDir string, start func() error) *serveTestDaemon {
	t.Helper()
	d := newServeTestDaemon(t, start)
	d.entry = waitForServeTestRendezvous(t, runDir)
	return d
}

// startServeTestDaemonWithin is startServeTestDaemon with an explicit startup
// ceiling; serve returning before it registers fails the wait at once.
func startServeTestDaemonWithin(t *testing.T, runDir string, within time.Duration, start func() error) *serveTestDaemon {
	t.Helper()
	d := newServeTestDaemon(t, start)
	d.entry = waitForServeTestRendezvousWithin(t, runDir, within, d.done)
	return d
}

// newServeTestDaemon starts start in the background without waiting for the
// daemon to register; the caller performs its own readiness check and sets
// entry before dialing.
func newServeTestDaemon(t *testing.T, start func() error) *serveTestDaemon {
	t.Helper()
	d := &serveTestDaemon{
		t:      t,
		done:   make(chan error, 1),
		exited: make(chan struct{}),
	}
	go func() {
		d.done <- start()
		close(d.exited)
	}()
	return d
}

// dialServeTestClient connects an appwire client to entry and initializes it
// with the test client name. The caller closes the client.
func dialServeTestClient(ctx context.Context, t *testing.T, entry rendezvous.Entry, clientName string) *appwire.Client {
	t.Helper()
	transport, err := dialServeEntry(ctx, entry)
	if err != nil {
		t.Fatalf("DialWebSocket: %v", err)
	}
	client := appwire.NewClient(transport)
	client.Start(context.WithoutCancel(ctx))
	if _, err := client.Initialize(ctx, appwire.InitializeParams{
		ClientInfo: appwire.ClientInfo{Name: clientName, Version: "test"},
	}); err != nil {
		client.Close()
		t.Fatalf("Initialize: %v", err)
	}
	return client
}

// dial connects a client to the daemon and initializes it with clientName.
func (d *serveTestDaemon) dial(ctx context.Context, clientName string) *appwire.Client {
	d.t.Helper()
	return dialServeTestClient(ctx, d.t, d.entry, clientName)
}

// shutdown asks the daemon to stop over thread/shutdown and fails the test if
// the call returns an error.
func (d *serveTestDaemon) shutdown(ctx context.Context) {
	d.t.Helper()
	if err := shutdownServeTestDaemon(ctx, d.entry); err != nil {
		d.t.Fatalf("thread/shutdown: %v", err)
	}
}

// shutdownErrorf asks the daemon to stop and reports a thread/shutdown error
// on the test without aborting the caller; cleanup paths that wait on the
// process use it to keep waiting after the report.
func (d *serveTestDaemon) shutdownErrorf(ctx context.Context) error {
	d.t.Helper()
	err := shutdownServeTestDaemon(ctx, d.entry)
	if err != nil {
		d.t.Errorf("thread/shutdown: %v", err)
	}
	return err
}

// stopIfRunning shuts the daemon down when the test failed before its explicit
// shutdown. A shutdown error is reported on the test.
func (d *serveTestDaemon) stopIfRunning(ctx context.Context) {
	d.t.Helper()
	select {
	case <-d.exited:
	default:
		if err := shutdownServeTestDaemon(ctx, d.entry); err != nil {
			d.t.Errorf("thread/shutdown: %v", err)
		}
	}
}

// awaitExit waits within for the serve call to return and fails the test on a
// timeout or a non-nil serve error.
func (d *serveTestDaemon) awaitExit(within time.Duration) {
	d.t.Helper()
	select {
	case err := <-d.done:
		<-d.exited
		if err != nil {
			d.t.Fatalf("runServe: %v", err)
		}
	case <-time.After(within):
		d.t.Fatalf("runServe did not exit after thread/shutdown")
	}
}

// awaitExitWithin waits for the serve call to return within the context's
// deadline and reports a timeout or a non-nil serve error on the test without
// aborting the caller, for cleanup paths that still have work to release.
func (d *serveTestDaemon) awaitExitWithin(ctx context.Context) {
	d.t.Helper()
	select {
	case err := <-d.done:
		<-d.exited
		if err != nil {
			d.t.Errorf("runServe: %v", err)
		}
	case <-ctx.Done():
		d.t.Errorf("runServe did not exit: %v", ctx.Err())
	}
}
