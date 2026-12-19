package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/acpdelegate"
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
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acpdiag/diagwire"
	"primeradiant.com/evener/internal/acplaunch"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/internal/reviewmcp"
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

func serveACP(ctx context.Context, cancel context.CancelFunc, deps serveDeps, profileID, resume, cwd, stateDir, runDir, addr string, replaySize int, configOptions []string, diagnosticFile string) (result error) {
	configuredHubToken := envvars.EVENERHubToken.Getenv()
	bindAddr, err := checkServeTokenAddress(addr, configuredHubToken, deps.resolveTCPAddr)
	if err != nil {
		return err
	}
	if err := validateLaunchConfigRoot(); err != nil {
		return err
	}
	cwd, err = filepath.Abs(cwd)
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
	w := &acpWorker{ctx: ctx, id: id, stateDir: stateDir, profile: profileID, serveDiag: deps.serveDiag}
	// One TaskStore per serve root: the resume seed reads this incarnation's
	// cursor and every surface mutation publishes from the same one.
	tasks := taskpkg.NewTaskStore(stateDir, id)
	// The private MCP service lives exactly as long as this worker's session.
	var surfaces *acpMCPService
	defer func() { surfaces.Close() }()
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
	var surfaceEver, delegationEver bool
	var admittedChildren []string
	var delegateAllowlist []string
	var launch acpLaunchProgress
	open := func() (*acpclient.Session, error) {
		root, err := userdirs.DefaultStateRoot()
		if err != nil {
			return nil, err
		}
		launch.root = root
		profile, err := acpprofile.Lookup(root, profileID)
		if err != nil {
			return nil, err
		}
		launch.profile, launch.resolved = profile, true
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
			// Pi suppresses the parent binding, children included.
			surfaceEver = profileID != "pi" && meta.MCPToolsEnabled
			delegationEver = profileID != "pi" && len(meta.MCPChildrenEnabled) > 0
			delegateAllowlist = acpMCPChildrenIntersection(meta.MCPChildrenEnabled, profile.MCPChildren())
			if surfaceEver || delegationEver {
				surfaces, err = startACPMCPService(ctx, deps.listen, acpMCPPolicy{
					surfaceEver:       surfaceEver,
					surfaceRevoked:    surfaceEver && !profile.MCPToolsEnabled(),
					delegationEver:    delegationEver,
					delegationRevoked: delegationEver && len(delegateAllowlist) == 0,
				}, w.promptLive, w.activeTurnID, cwd, stateDir, id, tasks, w.emit)
				if err != nil {
					return nil, err
				}
				surfaces.bindStore(w.store)
				servers, err = evenerMCPServers(surfaces)
				if err != nil {
					return nil, err
				}
			}
		} else if profileID != "pi" && (profile.MCPToolsEnabled() || len(profile.MCPChildren()) > 0) {
			// Pi stores the opt-in but does not forward session servers on this pin.
			surfaceEver = profile.MCPToolsEnabled()
			delegationEver = len(profile.MCPChildren()) > 0
			admittedChildren = profile.MCPChildren()
			delegateAllowlist = admittedChildren
			surfaces, err = startACPMCPService(ctx, deps.listen, acpMCPPolicy{surfaceEver: surfaceEver, delegationEver: delegationEver}, w.promptLive, w.activeTurnID, cwd, stateDir, id, tasks, w.emit)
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
		launch.env = cmd.Env
		initial, err := initialConfigOptions(configOptions)
		if err != nil {
			return nil, err
		}
		startup, stop := context.WithTimeout(ctx, 45*time.Second)
		defer stop()
		launch.opened = true
		child, err := acpclient.Open(startup, cmd, cwd, vendorID, servers, w, profile.Secrets(cmd), initial...)
		if err != nil {
			if child != nil {
				// Open kept the handle because its close could not confirm exit.
				_ = child.Close()
			}
			return nil, err
		}
		// An unconfigured fresh launch learns the default options this
		// installation advertises; a launch carrying explicit overrides skips
		// the cache refresh so overridden currentValues never replace defaults
		// shown on the next New Session draft.
		if resume == "" && len(initial) == 0 {
			advertised := acplaunch.AdvertisedOptions(child.ConfigOptions())
			if saveErr := acpprofile.SaveAdvertisedOptions(root, profile.ID, profile.Fingerprint(), advertised); saveErr != nil {
				_, _ = fmt.Fprintln(deps.diagnosticOut(), "evener serve: could not record harness config options")
			}
		}
		return child, nil
	}
	child, openErr := open()
	resumeFailure, resumeFailed := launch.reportOutcome(ctx, deps.diagnosticOut(), profileID, resume, cwd, diagnosticFile, openErr)
	if openErr != nil && resume == "" {
		startErr := fmt.Errorf("start ACP profile %q: %w", profileID, openErr)
		if errors.Is(openErr, acpclient.ErrStartAuthRequired) {
			_, _ = fmt.Fprintln(deps.diagnosticOut(), "evener serve:", startErr)
			return subcommandExitError(cmdutil.ExitACPStartAuthRequired)
		}
		// A start that ran no harness, or whose harness is confirmed exited
		// with no session created, is refused: the draft stays retryable after
		// repair. Any other failure may have created a session and stays
		// uncertain.
		if launchErr, ok := errors.AsType[*acpclient.LaunchError](openErr); !launch.opened || ok && launchErr.Refused() {
			_, _ = fmt.Fprintln(deps.diagnosticOut(), "evener serve:", startErr)
			return subcommandExitError(cmdutil.ExitACPStartRefused)
		}
		return startErr
	}
	harnessBound := child != nil && openErr == nil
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
		if surfaceEver || delegationEver {
			meta, err := schema.LoadSessionMeta(stateDir, id)
			if err != nil {
				return err
			}
			meta.MCPToolsEnabled = surfaceEver
			if delegationEver {
				meta.MCPChildrenEnabled = admittedChildren
			}
			if surfaceEver {
				meta.Config.MemoryProjectID = resolveMemoryProjectID(execenv.NewLocalExecutionEnvironment(cwd), deps.diagnosticOut())
			}
			if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
				return err
			}
		}
	}
	if surfaces != nil && delegationEver {
		// The controller is bound before the surface commits, beside the store
		// the surface reads: a committed delegation call never finds it nil.
		driver := deps.newDelegateDriver(stateDir, cwd).bindWorker(w)
		driver.diagnosticOut = deps.diagnosticOut()
		controller, controllerErr := acpdelegate.New(acpdelegate.Options{
			StateDir:       stateDir,
			OwnerSessionID: id,
			WorkingDir:     cwd,
			Allowlist:      delegateAllowlist,
			Driver:         driver,
			OnTransition:   w.publishDelegateTransition,
			OnError: func(err error) {
				serveLogf(deps.serveDiag, id, "acp delegate: %v", err)
			},
		})
		if controllerErr != nil {
			return controllerErr
		}
		surfaces.bindDelegates(controller)
		w.driver = driver
		w.delegates.Store(controller)
		// A restarted worker re-opens every child this journal holds, so a crash
		// that lost a child's archive or left its run open repairs before the
		// first call reaches it.
		reconcileCtx, reconcileStop := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		controller.Reconcile(reconcileCtx)
		reconcileStop()
		defer func() {
			_ = controller.Close()
			driver.closeAll()
		}()
	}
	if child != nil {
		// The binding exists only once the vendor accepted session/new (or its
		// supported resume) and the store the surface reads is bound; until
		// then every tool call is a binding refusal. A history-only resume has
		// no child and never commits.
		surfaces.markCommitted()
	}
	listener, err := deps.listen(ctx, "tcp", bindAddr)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }() // Serve closes the listener; setup errors must close it too.
	token, err := resolveServeHubToken(listener, configuredHubToken)
	if err != nil {
		return err
	}
	listenerLifetime, err := daemonprocess.PrepareListenerLifetime(stateDir, id)
	if err != nil {
		return fmt.Errorf("prepare listener lifetime: %w", err)
	}
	mcpToolsEnabled := surfaceEver
	mcpDelegationEnabled := delegationEver
	if !mcpToolsEnabled && !mcpDelegationEnabled && resume != "" && profileID != "pi" {
		// A resumed root that opted in keeps its human-verb and task surfaces
		// even when the harness could not be restored: the persisted opt-in
		// outlives the profile that recorded it, and the verbs below serve
		// the saved state through the headless journal and the file-backed
		// stores, not through the harness.
		if meta, err := schema.LoadSessionMeta(stateDir, id); err == nil {
			mcpToolsEnabled = meta.MCPToolsEnabled
			mcpDelegationEnabled = len(meta.MCPChildrenEnabled) > 0
		}
	}
	srv := server.NewServer(server.ServerConfig{ACPHarness: profileID, MCPToolsEnabled: mcpToolsEnabled, MCPDelegationEnabled: mcpDelegationEnabled, AppReplaySize: replaySize, HubToken: token, AllowedHost: listener.Addr().String(), StateDir: stateDir})
	defer srv.Close()
	if mcpToolsEnabled {
		// The worker has no native Session, so the shared-notes and task
		// verbs a native session serves run over the same headless
		// client-mutation journal and file-backed task store the MCP
		// surface uses. The notes journal is loaded on demand so a corrupt
		// notes file never prevents resuming the conversation or serving
		// its Tasks surface, and repairing the file restores editing on the
		// next call without restarting the harness.
		var (
			headlessMu sync.Mutex
			headless   *agent.HeadlessClientMutationStore
		)
		loadHeadless := func(clientMutationID string) (*agent.HeadlessClientMutationStore, error) {
			headlessMu.Lock()
			defer headlessMu.Unlock()
			if headless != nil {
				return headless, nil
			}
			store, err := agent.NewHeadlessClientMutationStore(stateDir, id, agent.HeadlessClientMutationConfig{
				NoSteering: true,
				UpdateMeta: w.store.UpdateMeta,
			})
			if err != nil {
				return nil, agent.NormalizeClientMutationError(clientMutationID, err)
			}
			headless = store
			return headless, nil
		}
		srv.SetNotesHumanSetFunc(func(clientMutationID, note string) (appwire.NotesHumanSetResponse, error) {
			store, err := loadHeadless(clientMutationID)
			if err != nil {
				return appwire.NotesHumanSetResponse{}, err
			}
			response, err := store.SetHumanNote(clientMutationID, note)
			if err != nil {
				return response, err
			}
			var agentNote string
			if meta, err := schema.LoadSessionMeta(stateDir, id); err != nil {
				serveLogf(deps.serveDiag, id, "ACP notes/human/set: read saved whiteboard: %v", err)
			} else {
				agentNote = meta.AgentNote
			}
			w.emit(events.New(events.NotesUpdatedData{HumanNote: response.Note, AgentNote: agentNote}))
			return response, nil
		})
		srv.SetUrlsRemoveFunc(func(clientMutationID, urlID string) (bool, error) {
			store, err := loadHeadless(clientMutationID)
			if err != nil {
				return false, err
			}
			removed, err := store.RemoveSessionURL(clientMutationID, urlID)
			if err != nil || !removed {
				return removed, err
			}
			if updated, err := schema.LoadSessionMeta(stateDir, id); err != nil {
				serveLogf(deps.serveDiag, id, "ACP urls/remove: read saved URL list: %v", err)
			} else {
				w.emit(events.New(events.UrlsUpdatedData{URLs: sessionURLEventData(updated.SessionURLs)}))
			}
			return true, nil
		})
		srv.SetTasksFunc(func() ([]appwire.Task, error) {
			if err := tasks.Load(); err != nil {
				return nil, err
			}
			view := tasks.View()
			if view == nil {
				return []appwire.Task{}, nil
			}
			return view, nil
		})
	}
	ref := appwire.Ref{SourceID: "local", ThreadID: id}.String()
	prepared, err := deps.prepareAppIdentity("local", id, ref, w.store.TranscriptPath())
	if err != nil {
		return err
	}
	hooks := srv.TranscriptHistoryHooks(id)
	w.store.SetHistoryHooks(hooks.Recorded, hooks.Published)
	// A delegated child's transcript lives beside the root's, under the same
	// state-dir convention every session/transcript lookup in this codebase
	// uses; the child's history is projected from it from its first record on.
	srv.SetDescendantTranscriptPathFunc(func(threadID string) string {
		return schema.SessionTranscriptPath(stateDir, threadID)
	})
	srv.ReplaceAppIdentity(prepared.WithRecordedLength(w.store.RecordedLength()).WithBootGeneration(w.store.BootGeneration()), nil)
	if resume != "" {
		// ACP has no native session to sample, so seed the envelope from the
		// persisted whiteboard and task list. A resumed root keeps serving its
		// saved state even when the harness could not restore the session;
		// without this seed its thread/read would report none. The task seed
		// also installs the shared store's publication cursor, so later task
		// updates pass the event stream's fence.
		seed := server.AppResumeSeed{TaskStoreOwnerSessionID: id}
		if meta, err := schema.LoadSessionMeta(stateDir, id); err != nil {
			serveLogf(deps.serveDiag, id, "ACP resume: read saved whiteboard: %v", err)
		} else {
			seed.HumanNote = meta.HumanNote
			seed.AgentNote = meta.AgentNote
			for _, entry := range meta.SessionURLs {
				seed.URLs = append(seed.URLs, appwire.SessionURL{ID: entry.ID, URL: entry.URL, Label: entry.Label, AddedBy: entry.AddedBy, AddedAt: entry.AddedAt})
			}
		}
		if canonical, err := acpHumanNote(stateDir, id, seed.HumanNote); err != nil {
			serveLogf(deps.serveDiag, id, "ACP resume: read canonical human note: %v", err)
		} else {
			seed.HumanNote = canonical
		}
		if err := tasks.Load(); err != nil {
			serveLogf(deps.serveDiag, id, "ACP resume: read saved task list: %v", err)
		} else {
			summary := taskpkg.Summarize(tasks.View())
			seed.Tasks = &appwire.TaskAggregate{
				Total:     summary.Total,
				Done:      summary.Done,
				Cancelled: summary.Cancelled,
				Remaining: summary.Remaining,
			}
			if summary.Current != nil {
				seed.Tasks.Current = &appwire.TaskSummary{ID: summary.Current.ID, Description: summary.Current.Description}
			}
			seed.TaskPublicationEpoch, seed.TaskPublicationRevision = tasks.PublicationCursor()
		}
		srv.SeedAppResumeState(seed)
	} else {
		// A fresh ACP root has no session-start event either, so the event
		// fence would drop every task update the surface publishes. Seed the
		// shared store's publication cursor, with the empty list a new thread
		// starts from.
		seed := server.AppResumeSeed{TaskStoreOwnerSessionID: id, Tasks: &appwire.TaskAggregate{}}
		seed.TaskPublicationEpoch, seed.TaskPublicationRevision = tasks.PublicationCursor()
		srv.SeedAppResumeState(seed)
	}
	w.srv.Store(srv)
	w.child = child
	// A resumed worker re-admits every child its journal holds; project each
	// one's descendant row now so an idle child stays readable by its own ref
	// and subscribable before a follow-up binds its vendor session.
	if controller := w.delegates.Load(); controller != nil {
		for _, child := range controller.Children() {
			ref, err := appwire.ParseRef(child.ThreadRef)
			if err != nil {
				continue
			}
			w.publishChild(ref.ThreadID, events.New(events.SessionStartData{
				WorkingDir: cwd,
				ACPHarness: child.Harness,
				Restored:   true,
				State:      appwire.ThreadStatusIdle,
			}))
		}
	}
	srv.UpdateSessionInfo(id, "", "")
	srv.SetWorkingDir(cwd)
	srv.SetState(appwire.ThreadStatusIdle)
	srv.SetShutdownFunc(cancel)
	srv.SetPreShutdownFunc(func() {
		// The fence lands before the reply, so every caller that observes the
		// shutdown answer also observes refused admissions and closed children.
		w.shuttingDown.Store(true)
		w.intentional.Store(true)
		if controller := w.delegates.Load(); controller != nil {
			controller.BeginShutdown()
			w.drainDelegates()
		}
	})
	if mcpDelegationEnabled {
		// The hosted children's reads are addressed through this root: the
		// activity, delegate, job and watch collections all resolve here.
		w.installActivityHooks(srv)
		// A reconciled controller closes a saved child's resumability even
		// without a harness session; only a session this worker established
		// makes the single-run stop real.
		if w.delegates.Load() != nil {
			w.installPermanentDelegateStop(srv)
			if harnessBound {
				w.installDelegateStops(srv)
			}
		}
	}
	srv.SetClientMutationStatusFunc(func(keys []string) []appwire.MutationReceipt {
		receipts := w.store.MutationStatus(keys)
		// The vendor turns live in acp.json and the headless human surfaces in
		// mutations/<id>.json. The hub merges both journals for its clients; a
		// direct owner reads only this callback, so the same merge runs here.
		native, err := agent.ReadPersistedClientMutationStatus(w.stateDir, w.id, keys)
		if err != nil {
			// The native journal is one input, not the whole answer: a snapshot
			// that cannot be read must not discard the acp.json receipts.
			return receipts
		}
		return agent.MergeMutationReceipts(keys, receipts, native)
	})
	srv.SetRetrySafeTurnFunctions(server.RetrySafeTurnFunctions{Start: w.start, Interrupt: w.interrupt})
	srv.SetACPPermissionResolver(w.resolvePermission)
	if !harnessBound {
		if resumeFailed {
			// The diagnostic is in place before the failure status announces
			// the thread read-only, so a client that re-reads finds both.
			if err := acpbridge.SaveHarnessFailure(stateDir, id, resumeFailure); err != nil {
				serveLogf(deps.serveDiag, id, "ACP resume: could not save the thread's harness failure: %v", err)
			}
			wire := diagwire.Wire(resumeFailure)
			srv.SetACPHarnessDiagnostic(&wire, acpdiag.Render(resumeFailure))
		}
		srv.SetACPHarnessFailure("Saved conversation. This harness could not restore its session. Start a new thread to continue.")
		serveLogf(deps.serveDiag, id, "ACP history only: %v", openErr)
	} else if resume != "" {
		// A restored session supersedes the failure an earlier binding left.
		if err := acpbridge.ClearHarnessFailure(stateDir, id); err != nil {
			serveLogf(deps.serveDiag, id, "ACP resume: could not clear the thread's harness failure: %v", err)
		}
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
		w.launch = acplaunch.Input{
			Root: launch.root, ID: profileID, Profile: launch.profile, Resolved: true,
			Env: launch.env, Launcher: acpdiag.LauncherSession, WorkingDir: cwd,
		}
		if resume != "" {
			w.launch.Launcher = acpdiag.LauncherResume
		}
		w.observeExit(child)
	}
	return serveOwnerHTTP(ctx, cancel, deps, srv, listener, listenerLifetime, w.closeAndReleaseStore)
}

// validateLaunchConfigRoot refuses a relative EVENER_LAUNCH_CONFIG_ROOT before
// the harness process starts. Unset means the default user config root and an
// explicitly empty value means no user layer; a relative root would resolve
// against this worker's working directory, letting a checkout choose the user
// launch configuration.
func validateLaunchConfigRoot() error {
	root, ok := envvars.EVENERLaunchConfigRoot.LookupEnv()
	if !ok || root == "" {
		return nil
	}
	if !filepath.IsAbs(root) {
		return fmt.Errorf("EVENER_LAUNCH_CONFIG_ROOT must be an absolute path, got %q", root)
	}
	return nil
}

// sessionURLEventData converts a persisted URL list into the event payload's
// entries, shared by the resume seed and the human remove verb.
func sessionURLEventData(urls []schema.SessionURL) []events.SessionURLData {
	entries := make([]events.SessionURLData, 0, len(urls))
	for _, entry := range urls {
		entries = append(entries, events.SessionURLData{
			ID:      entry.ID,
			URL:     entry.URL,
			Label:   entry.Label,
			AddedBy: entry.AddedBy,
			AddedAt: entry.AddedAt,
		})
	}
	return entries
}

// acpMCPChildrenIntersection returns the ids both allowlists name, preserving
// the first list's order. It is the effective delegation allowlist.
func acpMCPChildrenIntersection(a, b []string) []string {
	out := []string{}
	for _, id := range a {
		if slices.Contains(b, id) {
			out = append(out, id)
		}
	}
	return out
}

// acpLaunchProgress is what the diagnostic of a failed open needs to know: how
// far the open got before it failed.
type acpLaunchProgress struct {
	root     string
	profile  acpprofile.Profile
	resolved bool
	env      []string
	// opened is set once acpclient.Open is about to run: a failure before
	// that point ran no harness process.
	opened bool
}

// reportOutcome clears the profile's recorded failure after a successful open
// and otherwise saves the failure's diagnostic. Nothing is saved when the open
// failed before the state root was known. ok is true only for a failed resume
// whose diagnostic was built: the thread keeps that diagnostic.
func (l acpLaunchProgress) reportOutcome(ctx context.Context, out io.Writer, profileID, resume, cwd, diagnosticFile string, openErr error) (acpdiag.Diagnostic, bool) {
	if l.root == "" {
		return acpdiag.Diagnostic{}, false
	}
	if openErr == nil {
		reportDiagnosticFailure(out, profileID, acpdiag.Clear(l.root, profileID))
		return acpdiag.Diagnostic{}, false
	}
	launcher := acpdiag.LauncherSession
	if resume != "" {
		launcher = acpdiag.LauncherResume
	}
	env := l.env
	if env == nil {
		env = l.profile.Environment(os.Environ())
	}
	in := acplaunch.Input{
		Root: l.root, ID: profileID, Profile: l.profile, Resolved: l.resolved,
		Env: env, Launcher: launcher, WorkingDir: cwd, Err: openErr,
	}
	// The hub that spawned a fresh start takes the diagnostic from the file it
	// named; every other failure goes to the history. The hub also stops a
	// worker that outlasts its startup deadline, so a cancelled start still
	// leaves its diagnostic for the hub to classify.
	if resume != "" {
		return recordLaunchDiagnostic(ctx, out, in)
	}
	if diagnosticFile == "" {
		recordLaunchDiagnostic(ctx, out, in)
		return acpdiag.Diagnostic{}, false
	}
	in.Now = time.Now()
	in.KeepCancelled = true
	if d, ok := acplaunch.Diagnose(ctx, in); ok {
		reportDiagnosticFailure(out, profileID, acpdiag.WriteLaunchFile(diagnosticFile, d))
	}
	return acpdiag.Diagnostic{}, false
}

// recordLaunchDiagnostic files why a harness failed to launch in its profile's
// history. A failure to file it never changes the launch's outcome.
func recordLaunchDiagnostic(ctx context.Context, out io.Writer, in acplaunch.Input) (acpdiag.Diagnostic, bool) {
	in.Now = time.Now()
	d, ok := acplaunch.Diagnose(ctx, in)
	if ok {
		reportDiagnosticFailure(out, in.ID, acpdiag.Record(in.Root, d))
	}
	return d, ok
}

// reportDiagnosticFailure notes that a launch diagnostic could not be saved.
// Saving never changes a launch's outcome, and the line names no harness text.
func reportDiagnosticFailure(out io.Writer, profileID string, err error) {
	if err != nil {
		_, _ = fmt.Fprintf(out, "evener serve: could not save the launch diagnostic for ACP profile %q: %v\n", profileID, err)
	}
}
