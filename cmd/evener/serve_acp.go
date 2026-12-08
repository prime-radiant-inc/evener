package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener/internal/rvreg"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/acpclient"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/reviewmcp"
	"primeradiant.com/evener/server"
)

// Native sandbox, plugin and provider flags configure the Evener agent only.
// Accepting them for an independent executable would promise a different run.
func validateACPLaunch(fs *flag.FlagSet) error {
	var err error
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "acp-harness", "addr", "dir", "state-dir", "run-dir", "app-replay-size", "resume", "resume-last":
			return
		default:
			if f.Value.String() != f.DefValue && err == nil {
				err = fmt.Errorf("--%s is not supported by ACP harnesses", f.Name)
			}
		}
	})
	return err
}

// evenerMCPServers returns the single stdio MCP descriptor that lets an
// opted-in ACP harness launch this Evener executable. The helper receives the
// address of the worker's private service and the grant for this one live
// binding; the grant is minted fresh for the binding and is not derived from
// any persisted secret.
func evenerMCPServers(service *acpMCPService) ([]acp.McpServer, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	exe, err = filepath.Abs(exe)
	if err != nil {
		return nil, err
	}
	return []acp.McpServer{{Stdio: &acp.McpServerStdio{
		Name:    "evener",
		Command: exe,
		Args:    []string{"acp-mcp-helper"},
		Env: []acp.EnvVariable{
			{Name: reviewmcp.AddrEnv, Value: service.addr},
			{Name: reviewmcp.GrantEnv, Value: service.grant},
		},
	}}}, nil
}

func serveACP(ctx context.Context, cancel context.CancelFunc, deps serveDeps, profileID, resume, cwd, stateDir, runDir, addr string, replaySize int) (result error) {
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
	// The private MCP service lives exactly as long as this worker's session.
	var surfaces *acpMCPService
	defer func() { surfaces.Close() }()
	defer func() {
		if w.store != nil {
			result = errors.Join(result, w.store.Close())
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
	optedIn := false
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
		var servers []acp.McpServer
		if resume != "" {
			// A restored root keeps the surface binding it was started with;
			// the current overlay never grants tools to a previously started
			// thread. When the overlay has since revoked its opt-in, the
			// binding still stands but refuses every surface tool.
			meta, err := schema.LoadSessionMeta(stateDir, id)
			if err != nil {
				return nil, err
			}
			if profileID != "pi" && meta.MCPToolsEnabled {
				surfaces, err = startACPMCPService(ctx, deps.listen, !profile.MCPToolsEnabled(), w.promptLive, cwd, stateDir, id)
				if err != nil {
					return nil, err
				}
				surfaces.bindStore(w.store)
				servers, err = evenerMCPServers(surfaces)
				if err != nil {
					return nil, err
				}
			}
		} else if profile.MCPToolsEnabled() && profileID != "pi" {
			// Pi stores the opt-in but does not forward session servers on this pin.
			optedIn = true
			surfaces, err = startACPMCPService(ctx, deps.listen, false, w.promptLive, cwd, stateDir, id)
			if err != nil {
				return nil, err
			}
			servers, err = evenerMCPServers(surfaces)
			if err != nil {
				return nil, err
			}
		}
		vendorID := ""
		if resume != "" {
			vendorID = w.store.VendorID()
			if vendorID == "" {
				return nil, errors.New("no recorded vendor session ID")
			}
		}
		cmd := profile.NewCommand(ctx, cwd)
		startup, stop := context.WithTimeout(ctx, 45*time.Second)
		defer stop()
		session, err := acpclient.Open(startup, cmd, cwd, vendorID, servers, w)
		if err == nil {
			// The binding exists only once the vendor accepted session/new (or
			// its supported resume); until then every tool call is a binding
			// refusal.
			surfaces.markCommitted()
		}
		return session, err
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
		surfaces.bindStore(w.store)
		if err := w.store.SetVendorID(child.ID()); err != nil {
			return err
		}
		// Persist the surfaces this binding started with, so a resume keeps
		// them and a plain ACP start records neither.
		if optedIn {
			meta, err := schema.LoadSessionMeta(stateDir, id)
			if err != nil {
				return err
			}
			meta.MCPToolsEnabled = true
			meta.Config.MemoryProjectID = resolveMemoryProjectID(execenv.NewLocalExecutionEnvironment(cwd), deps.diagnosticOut())
			if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
				return err
			}
		}
	}
	listener, err := deps.listen(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }() // Serve closes the listener; setup errors must close it too.
	token := envvars.EVENERHubToken.Getenv()
	mcpToolsEnabled := surfaces != nil
	srv := server.NewServer(server.ServerConfig{ACPHarness: profileID, MCPToolsEnabled: mcpToolsEnabled, AppReplaySize: replaySize, HubToken: token, AllowedHost: listener.Addr().String(), StateDir: stateDir})
	defer srv.Close()
	if mcpToolsEnabled {
		// The worker has no native Session, so the shared-notes and task
		// verbs a native session serves run over the same headless
		// client-mutation journal and file-backed task store the MCP
		// surface uses.
		headless, err := agent.NewHeadlessClientMutationStore(stateDir, id, agent.HeadlessClientMutationConfig{
			NoSteering: true,
			UpdateMeta: w.store.UpdateMeta,
		})
		if err != nil {
			return err
		}
		srv.SetNotesHumanSetFunc(headless.SetHumanNote)
		srv.SetUrlsRemoveFunc(func(clientMutationID, urlID string) (bool, error) {
			meta, err := schema.LoadSessionMeta(stateDir, id)
			if err != nil {
				return false, err
			}
			return headless.RemoveSessionURL(clientMutationID, urlID, meta.SessionURLs)
		})
		srv.SetTasksFunc(func() []appwire.Task {
			store := taskpkg.NewTaskStore(stateDir, id)
			if err := store.Load(); err != nil {
				return nil
			}
			return store.View()
		})
	}
	ref := appwire.Ref{SourceID: "local", ThreadID: id}.String()
	prepared, err := deps.prepareAppIdentity("local", id, ref, w.store.TranscriptPath())
	if err != nil {
		return err
	}
	hooks := srv.TranscriptHistoryHooks(id)
	w.store.SetHistoryHooks(hooks.Recorded, hooks.Published)
	srv.ReplaceAppIdentity(prepared.WithRecordedLength(w.store.RecordedLength()).WithBootGeneration(w.store.BootGeneration()), nil)
	if resume != "" {
		// ACP has no native session to sample, so seed the envelope's
		// shared-notes carriers from the persisted whiteboard. A resumed root
		// keeps serving its saved notes even when the harness could not restore
		// the session; without this seed its thread/read would report none.
		if meta, err := schema.LoadSessionMeta(stateDir, id); err != nil {
			serveLogf(deps.serveDiag, id, "ACP resume: read saved whiteboard: %v", err)
		} else {
			srv.RecordAppEvent(events.New(events.NotesUpdatedData{HumanNote: meta.HumanNote, AgentNote: meta.AgentNote}))
			if len(meta.SessionURLs) > 0 {
				urls := make([]events.SessionURLData, 0, len(meta.SessionURLs))
				for _, entry := range meta.SessionURLs {
					urls = append(urls, events.SessionURLData{ID: entry.ID, URL: entry.URL, Label: entry.Label, AddedBy: entry.AddedBy, AddedAt: entry.AddedAt})
				}
				srv.RecordAppEvent(events.New(events.UrlsUpdatedData{URLs: urls}))
			}
		}
	}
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
	defer removeRendezvousAtShutdown(registration.Remove, deps.rendezvousRetryPause, func(err error) { serveLogf(deps.serveDiag, id, "remove ACP rendezvous: %v", err) })
	if child != nil {
		w.observeExit(child)
	}
	return serveOwnerHTTP(ctx, cancel, deps, srv, listener, w.close)
}
