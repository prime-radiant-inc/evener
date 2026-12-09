package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener/internal/rvreg"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/acpclient"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/server"
)

// Native sandbox, plugin and provider flags configure the Evener agent only.
// Accepting them for an independent executable would promise a different run.
func validateACPLaunch(fs *flag.FlagSet) error {
	var err error
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "acp-harness", "acp-config-option", "addr", "dir", "state-dir", "run-dir", "app-replay-size", "resume", "resume-last":
			return
		default:
			if f.Value.String() != f.DefValue && err == nil {
				err = fmt.Errorf("--%s is not supported by ACP harnesses", f.Name)
			}
		}
	})
	return err
}

// initialConfigOptions parses repeated <option id>=<value> flag entries into
// the session setup shape. The harness ignores option ids it does not know.
func initialConfigOptions(entries []string) ([]acp.InitialSessionConfigOption, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	out := make([]acp.InitialSessionConfigOption, 0, len(entries))
	for _, entry := range entries {
		id, value, ok := strings.Cut(entry, "=")
		id, value = strings.TrimSpace(id), strings.TrimSpace(value)
		if !ok || id == "" || value == "" {
			return nil, fmt.Errorf("--acp-config-option needs <option id>=<value> (got %q)", entry)
		}
		out = append(out, acp.InitialSessionConfigOption{ValueId: &acp.InitialSessionConfigOptionValueId{
			ConfigId: acp.SessionConfigId(id), Value: acp.SessionConfigValueId(value),
		}})
	}
	return out, nil
}

func serveACP(ctx context.Context, cancel context.CancelFunc, deps serveDeps, profileID, resume, cwd, stateDir, runDir, addr string, replaySize int, configOptions []string) (result error) {
	cwd, err := filepath.Abs(cwd)
	if err != nil {
		return err
	}
	id := resume
	if id == "" {
		id, err = identifier.NewSessionID()
		if err != nil {
			return err
		}
	}
	w := &acpWorker{ctx: ctx, id: id, stateDir: stateDir, profile: profileID}
	var removeOwnerEntry func()
	defer func() {
		if w.store != nil {
			result = errors.Join(result, w.store.Close())
		}
		// The store's close releases the session livelock a resumed worker
		// mints to prove this owner is gone, and the hub launches that resume
		// the moment the rendezvous entry disappears. Spending the entry first
		// would let that resume die minting a lock the retirement signal
		// claimed was free, so the entry is removed last.
		if removeOwnerEntry != nil {
			removeOwnerEntry()
		}
	}()
	// Never start a different vendor session when an old session ID is missing.
	if resume != "" {
		w.store, err = acpbridge.Open(stateDir, id, profileID, cwd)
		if err != nil {
			return err
		}
		// The store's livelock proves the previous worker is gone: end the
		// vendor it left running before this worker spawns its own.
		acpbridge.ReapVendorGroup(stateDir, id)
	}
	open := func() (*acpclient.Session, error) {
		root, err := userdirs.DefaultStateRoot()
		if err != nil {
			return nil, err
		}
		profile, err := acpprofile.Lookup(root, profileID)
		if err != nil {
			return nil, err
		}
		w.turnObservation = profile.TurnObservation(root)
		vendorID := ""
		if resume != "" {
			vendorID = w.store.VendorID()
			if vendorID == "" {
				return nil, errors.New("no recorded vendor session ID")
			}
		}
		cmd := profile.NewCommand(ctx, cwd)
		initial, err := initialConfigOptions(configOptions)
		if err != nil {
			return nil, err
		}
		startup, stop := context.WithTimeout(ctx, 45*time.Second)
		defer stop()
		child, err := acpclient.Open(startup, cmd, cwd, vendorID, w, initial...)
		if err != nil {
			return nil, err
		}
		// An unconfigured fresh launch learns the default options this
		// installation advertises; a launch carrying explicit overrides skips
		// the cache refresh so overridden currentValues never replace defaults
		// shown on the next New Session draft.
		if resume == "" && len(initial) == 0 {
			advertised := acpprofile.FromSessionConfigOptions(child.ConfigOptions())
			if saveErr := acpprofile.SaveAdvertisedOptions(root, profile.ID, profile.Fingerprint(), advertised); saveErr != nil {
				_, _ = fmt.Fprintln(deps.diagnosticOut(), "evener serve: could not record harness config options")
			}
		}
		return child, nil
	}
	child, openErr := open()
	if openErr != nil && resume == "" {
		startErr := fmt.Errorf("start ACP profile %q: %w", profileID, openErr)
		if errors.Is(openErr, acpclient.ErrStartAuthRequired) {
			_, _ = fmt.Fprintln(deps.diagnosticOut(), "evener serve:", startErr)
			return subcommandExitError(cmdutil.ExitACPStartAuthRequired)
		}
		// The harness process never ran, so no session/new can have gone out:
		// the launch is refused, and the draft stays retryable after repair.
		if errors.Is(openErr, acpclient.ErrStartFailed) {
			_, _ = fmt.Fprintln(deps.diagnosticOut(), "evener serve:", startErr)
			return subcommandExitError(cmdutil.ExitACPStartFailed)
		}
		return startErr
	}
	if child != nil {
		defer func() {
			closeErr := child.Close()
			// The harness exited and its group was killed: the claim is spent.
			// On a close that could not confirm exit the claim stays, so the
			// hub's reap ends the group this worker is leaving behind anyway.
			if closeErr == nil {
				acpbridge.RetireVendorGroup(stateDir, id)
			}
			result = errors.Join(result, closeErr)
		}()
		// The worker durably claims the harness process group so the hub, or
		// this thread's next worker, can end it if this worker dies without
		// teardown.
		if pgid, started, ok := child.ProcessIdentity(); ok {
			if err := acpbridge.SaveVendorGroup(stateDir, id, pgid, started); err != nil {
				return err
			}
		}
	}
	if resume == "" {
		w.store, err = acpbridge.Open(stateDir, id, profileID, cwd)
		if err != nil {
			return err
		}
		if err := w.store.SetVendorID(child.ID()); err != nil {
			return err
		}
	}
	listener, err := deps.listen(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }() // Serve closes the listener; setup errors must close it too.
	token := envvars.EVENERHubToken.Getenv()
	srv := server.NewServer(server.ServerConfig{ACPHarness: profileID, AppReplaySize: replaySize, HubToken: token, AllowedHost: listener.Addr().String(), StateDir: stateDir})
	defer srv.Close()
	ref := appwire.Ref{SourceID: "local", ThreadID: id}.String()
	prepared, err := deps.prepareAppIdentity("local", id, ref, w.store.TranscriptPath())
	if err != nil {
		return err
	}
	hooks := srv.TranscriptHistoryHooks(id)
	w.store.SetHistoryHooks(hooks.Recorded, hooks.Published)
	srv.ReplaceAppIdentity(prepared.WithRecordedLength(w.store.RecordedLength()).WithBootGeneration(w.store.BootGeneration()), nil)
	w.srv = srv
	w.child = child
	srv.UpdateSessionInfo(id, "", "")
	srv.SetWorkingDir(cwd)
	srv.SetState(appwire.ThreadStatusIdle)
	srv.SetShutdownFunc(cancel)
	srv.SetClientMutationStatusFunc(w.store.MutationStatus)
	srv.SetRetrySafeTurnFunctions(server.RetrySafeTurnFunctions{Start: w.start, Interrupt: w.interrupt})
	srv.SetACPPermissionResolver(w.resolvePermission)
	if openErr != nil {
		srv.SetACPHarnessFailure("Saved conversation. This harness could not restore its session. Start a new thread to continue.")
		serveLogf(deps.serveDiag, id, "ACP history only: %v", openErr)
	}
	entry := serveOwnerEntry(listener, id, ref, cwd, stateDir, token)
	entry.Agent = profileID
	registration := &rvreg.Registration{}
	if err = deps.register(registration, runDir, entry); err != nil {
		return fmt.Errorf("register ACP owner: %w", err)
	}
	removeOwnerEntry = func() {
		removeRendezvousAtShutdown(registration.Remove, deps.rendezvousRetryPause, func(err error) { serveLogf(deps.serveDiag, id, "remove ACP rendezvous: %v", err) })
	}
	if child != nil {
		w.observeExit(child)
	}
	return serveOwnerHTTP(ctx, cancel, deps, srv, listener, w.close)
}
