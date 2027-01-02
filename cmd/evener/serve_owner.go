package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/rendezvous"
)

func serveWorkspace(deps serveDeps, lf *launchFlags) (wd, sd string, project identifier.Project, err error) {
	wd = *lf.workDir
	if wd == "" {
		wd, err = deps.getwd()
		if err != nil {
			err = fmt.Errorf("cannot determine working directory: %w", err)
			return
		}
	}
	sd = *lf.stateDir
	if sd == "" {
		sd = envvars.EVENERStateDir.Getenv()
	}
	if sd == "" {
		project, sd, err = cmdutil.DefaultProjectStateDir(wd)
		if err != nil {
			err = fmt.Errorf("resolve project state: %w", err)
			return
		}
	}
	// Discovery and the owner must address the same files from different working directories.
	sd, err = filepath.Abs(sd)
	if err == nil && project.ID == "" {
		project = cmdutil.ProjectForExplicitStateDir(wd, sd)
	}
	return
}

func serveRunDirectory(dir string) (string, error) {
	if dir == "" {
		dir = envvars.EVENERRunDir.Getenv()
	}
	if dir != "" {
		return dir, nil
	}
	d, err := rendezvous.DefaultDir()
	if err != nil {
		return "", fmt.Errorf("resolve runtime directory: %w", err)
	}
	return d, nil
}

func serveOwnerEntry(listener net.Listener, id, ref, cwd, stateDir, hubToken string) rendezvous.Entry {
	spawnedBy := "user"
	if envvars.EVENERHubSpawned.Getenv() == "1" {
		spawnedBy = "hub"
	}
	addr := listener.Addr().String()
	endpoint := "ws://" + addr + "/rpc"
	if listener.Addr().Network() == "unix" {
		endpoint = rendezvous.UnixEndpoint(addr)
	}
	return rendezvous.Entry{
		PID: os.Getpid(), Address: addr, Protocol: appwire.ProtocolVersion, Endpoint: endpoint,
		SourceID: "local", ThreadID: id, SessionID: id, WorkspaceRef: ref, InstanceID: id,
		WorkingDir: cwd, StateDir: stateDir, HubToken: hubToken, StartedAt: time.Now().UTC(),
		SpawnedBy: spawnedBy, CoordinatesTranscriptWrites: true,
	}
}

func serveOwnerHTTP(ctx context.Context, cancel context.CancelFunc, deps serveDeps, handler http.Handler, listener net.Listener, lifetime *daemonprocess.ListenerLifetime, drain func() error) error {
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: daemonHTTPReadHeaderTimeout, IdleTimeout: daemonHTTPIdleTimeout}
	done := make(chan error, 1)
	go func() {
		<-ctx.Done()
		release := lifetime.BeginShutdown()
		_ = srv.Close()
		drainErr := drain()
		release()
		done <- drainErr
	}()
	err := deps.serveHTTP(srv, listener)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		cancel()
		return errors.Join(err, <-done)
	}
	return <-done
}
