package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/acpdelegate"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/acpclient"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acplaunch"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/server"
)

// acpDelegateSpawnBudget bounds one child's ACP negotiation. The child process
// itself outlives the request: it runs under context.Background so a settled
// request never kills a resident delegate.
const acpDelegateSpawnBudget = 45 * time.Second

var (
	// acpDelegateRunDeadline bounds one generation's wall clock. A child that
	// outlives it is cancelled through the same grace path as a breach. A test
	// shrinks it to exercise the expiry path without a real two-minute wait.
	acpDelegateRunDeadline = 2 * time.Minute
	// acpDelegateCancelGrace is how long a breached or expired child gets to
	// answer its cancel notification before the owner closes it.
	acpDelegateCancelGrace = 5 * time.Second
	// acpDelegateBeforePrompt lets a test land a stop before a run's prompt.
	acpDelegateBeforePrompt func(d *acpDelegateDriver, childID string)
)

// acpDelegateDriver is the runtime the delegate controller drives: it spawns
// one hosted ACP child per admitted generation, keeps the resident visitor
// alive for a follow-up, and classifies each run's ending.
type acpDelegateDriver struct {
	stateDir   string
	workingDir string
	// worker is the root that hosts these children; child rows and their live
	// history are projected onto it, never onto a daemon of their own.
	worker *acpWorker
	// diagnosticOut is where a launch diagnostic that could not be saved is noted.
	diagnosticOut io.Writer
	// fullMode launches delegated children with their own ToolsOnly Evener host
	// and private MCP server so subagents run through Evener tools as well.
	// fullRevoked keeps children isolated while refusing tool execution when
	// the parent's full mode was revoked on resume.
	fullMode      bool
	fullRevoked   bool
	fullLaunchCfg acpFullLaunchConfig
	listen        func(context.Context, string, string) (net.Listener, error)

	mu       sync.Mutex
	children map[string]*acpDelegateChild
	// spawning holds the children still negotiating their first vendor session.
	spawning map[string]*acpDelegateSpawn
	// reasons records a closure a completed run requires, keyed by child, so
	// the controller can put it in the settlement batch.
	reasons map[string]string
	// closeSession confirms one child's vendor harness exited. Nil means
	// (*acpclient.Session).Close; a test can hold a close unconfirmed.
	closeSession func(session *acpclient.Session) error
}

// acpDelegateSpawn is one child's in-flight first binding; Close waits on done.
type acpDelegateSpawn struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// acpDelegateChild is one live child process and the archive it records into.
// The controller never sees these handles; the driver owns their teardown.
type acpDelegateChild struct {
	// sessionID keys the child's archive, its vendor-group claim and its
	// transcript lineage; the registry key stays the delegate id.
	sessionID  string
	session    *acpclient.Session
	store      *acpbridge.Store
	observer   *acpDelegateObserver
	fullHost   *acpFullHost
	surfaces   *acpMCPService
	toolStates *acpToolStateCache
	unwrapTool func(name string, rawInput json.RawMessage) (string, json.RawMessage, bool)
	promptLive *atomic.Bool
	// promptMu orders a run's start against a stop: a run that has not sent
	// its prompt yet can only be stopped by the cancel it reads there.
	promptMu      sync.Mutex
	runArmed      bool
	cancelPending bool
	runWG         sync.WaitGroup
	// retireMu serializes close attempts, so a retried retire never races a
	// concurrent one and the store closes exactly once.
	retireMu sync.Mutex
	once     sync.Once
	storeErr error
}

func newACPDelegateDriver(stateDir, workingDir string) *acpDelegateDriver {
	return &acpDelegateDriver{stateDir: stateDir, workingDir: workingDir, diagnosticOut: os.Stderr, children: map[string]*acpDelegateChild{}, spawning: map[string]*acpDelegateSpawn{}, reasons: map[string]string{}}
}

// errSpawnCancelled is the pre-bind stop's refusal: no prompt was sent.
var errSpawnCancelled = errors.New("acpdelegate: the child was stopped while binding")

// bindWorker names the root that hosts this driver's children, so their rows
// and live history project onto it.
func (d *acpDelegateDriver) bindWorker(worker *acpWorker) *acpDelegateDriver {
	d.worker = worker
	return d
}

// acpDelegationShuttingDown is the typed refusal every delegation verb answers
// once the parent session began its shutdown.
const acpDelegationShuttingDown appwire.ErrorInfo = "shutting_down"

// acpShuttingDownRefusal is the wire refusal a fenced delegation verb answers.
func acpShuttingDownRefusal() error {
	return appwire.WireError{
		Code:    appwire.CodeUnavailable,
		Message: "the parent session is shutting down",
		Data:    appwire.ErrorData{EvenerErrorInfo: acpDelegationShuttingDown},
	}
}

// acpDelegateRefusal maps a controller refusal onto the wire: an unknown child is
// the server's unknown-delegate identity, a shutdown is the typed fence, and any
// other refusal is the verb's ordinary unavailability.
func acpDelegateRefusal(err error) error {
	refusal, ok := errors.AsType[*acpdelegate.RefusalError](err)
	if !ok {
		return err
	}
	switch refusal.Code {
	case "unknown_child":
		return fmt.Errorf("%w %q", agent.ErrUnknownDelegate, refusal.Message)
	case acpdelegate.RefusalShuttingDown:
		return acpShuttingDownRefusal()
	default:
		return appwire.Unavailable(refusal.Message)
	}
}

// installPermanentDelegateStop binds evener/jobs/stop for owned ACP delegates
// and, in full-tools mode, for live Evener background shell jobs on the root
// or any resident full-mode delegated child.
func (w *acpWorker) installPermanentDelegateStop(srv *server.Server) {
	controller := w.delegates.Load()
	srv.SetJobStopFunc(func(ctx context.Context, request appwire.SessionStopRequest) (appwire.SessionStopResponse, error) {
		if request.Job != nil {
			owner := w.liveJobOwnerSession(request.Job.JobID)
			if owner == nil {
				if w.fullHost == nil {
					return appwire.SessionStopResponse{}, appwire.InvalidParams("this thread stops delegated children only")
				}
				owner = w.fullHost.session
			}
			res, err := owner.StopJobForManager(ctx, *request.Job)
			if err != nil {
				return appwire.SessionStopResponse{}, err
			}
			return appwire.SessionStopResponse{Job: &res}, nil
		}
		if request.OwnedDelegate == nil {
			return appwire.SessionStopResponse{}, appwire.InvalidParams("this thread stops delegated children only")
		}
		if controller == nil {
			return appwire.SessionStopResponse{}, fmt.Errorf("%w %q", agent.ErrUnknownDelegate, request.OwnedDelegate.DelegateID)
		}
		stop, err := controller.StopChild(ctx, request.OwnedDelegate.DelegateID, time.Duration(request.OwnedDelegate.MaxWaitMS)*time.Millisecond)
		if err != nil {
			return appwire.SessionStopResponse{}, acpDelegateRefusal(err)
		}
		return appwire.SessionStopResponse{Job: &appwire.SessionJobStopResponse{
			JobID:   request.OwnedDelegate.DelegateID,
			Status:  stop.Status,
			Outcome: stop.Outcome,
		}}, nil
	})
}

// installDelegateStops binds the single-run stop: ending a subagent's open run
// needs the harness session this worker established.
func (w *acpWorker) installDelegateStops(srv *server.Server) {
	controller := w.delegates.Load()
	srv.SetDelegateStopFunc(func(delegateID string) (appwire.DelegateStopOutcome, error) {
		if controller == nil {
			return "", fmt.Errorf("%w %q", agent.ErrUnknownDelegate, delegateID)
		}
		stopping, err := controller.StopLatestRun(context.WithoutCancel(w.ctx), delegateID)
		if err != nil {
			return "", acpDelegateRefusal(err)
		}
		if stopping {
			return appwire.DelegateStopStopping, nil
		}
		return appwire.DelegateStopNotRunning, nil
	})
}

// acpDelegateObserver keeps the current run's trailing-text capture. It holds a
// swappable pointer so a follow-up run reads only its own text.
type acpDelegateObserver struct {
	mu          sync.Mutex
	capture     *acpTrailingText
	updates     *acpUpdates
	breach      chan acpBreach
	store       *acpbridge.Store
	autoApprove func(acp.RequestPermissionRequest) (acp.PermissionOptionId, bool)
}

// begin starts one run's observation: its trailing text, its bounded activity
// ledger and the channel a crossed bound reports on.
func (o *acpDelegateObserver) begin(capture *acpTrailingText, updates *acpUpdates, breach chan acpBreach) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.capture = capture
	o.updates = updates
	o.breach = breach
}

// end detaches the current run's capture and updates before Flush and store
// settlement so late vendor notifications cannot race with or outlive the run.
func (o *acpDelegateObserver) end() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.capture = nil
	o.updates = nil
	o.breach = nil
}

func (o *acpDelegateObserver) Update(_ context.Context, n acp.SessionNotification) error {
	o.mu.Lock()
	capture := o.capture
	updates := o.updates
	breach := o.breach
	o.mu.Unlock()
	if capture != nil {
		capture.Apply(n.Update)
	}
	// A crossed bound never aborts the ACP stream: the latch freezes later
	// observations and the run's own goroutine decides how the child ends.
	if updates != nil {
		if err := updates.Apply(n.Update); err != nil && breach != nil {
			select {
			case breach <- updates.breachKind():
			default:
			}
		}
	}
	return nil
}

// Permission auto-approves requests scoped strictly to Evener's own MCP server
// when configured by a full-mode adapter, and denies every other request: a
// delegated child has no human to answer vendor prompts. Each refusal leaves
// one bounded SYSTEM observation in the child's transcript, so the auto-cancel
// is auditable without reaching the root's permission surface.
func (o *acpDelegateObserver) Permission(_ context.Context, r acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	o.mu.Lock()
	store := o.store
	autoApprove := o.autoApprove
	o.mu.Unlock()
	if autoApprove != nil && len(r.Options) > 0 && len(r.Options) <= 32 {
		if optID, ok := autoApprove(r); ok && optID != "" {
			for _, offered := range r.Options {
				if offered.OptionId == optID && offered.Name != "" {
					return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeSelected(optID)}, nil
				}
			}
		}
	}
	if store != nil {
		_ = store.RecordSystemObservation(fmt.Sprintf(
			"auto-cancelled a delegated child's permission request for tool call %q: a delegated child has no human to answer it",
			string(r.ToolCall.ToolCallId)))
	}
	return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
}

// CheckAdmission resolves the pinned environment tail: a missing installation,
// then a blocked launch, then a launch configuration the ACP owner cannot
// enforce. Native-harness and allowlist refusals are the controller's.
func (d *acpDelegateDriver) CheckAdmission(_ context.Context, harness string) (acpdelegate.LaunchCheck, error) {
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		return acpdelegate.LaunchCheck{}, err
	}
	entry, found, err := acpprofile.Inspect(root, harness)
	if err != nil {
		return acpdelegate.LaunchCheck{}, err
	}
	if !found || !entry.Installed || !entry.Registered {
		return acpdelegate.LaunchCheck{State: acpdelegate.LaunchNotInstalled, NextStep: missingProgramNextStep(harness, entry)}, nil
	}
	if entry.LaunchBlocked {
		return acpdelegate.LaunchCheck{State: acpdelegate.LaunchBlocked}, nil
	}
	if _, err := launchconfig.AdmitACPLaunch(delegateLaunchConfigRoot(), d.workingDir); err != nil {
		return acpdelegate.LaunchCheck{State: acpdelegate.LaunchRefused}, nil //nolint:nilerr // a launch-config refusal is the typed LaunchRefused state the controller maps onto the tool envelope, not an operational error
	}
	return acpdelegate.LaunchCheck{State: acpdelegate.LaunchReady}, nil
}

// delegateLaunchConfigRoot resolves the user launch layer the way the hub
// forwards it: an explicitly set absolute root wins, an explicitly empty value
// means no user layer, and unset means the default config root.
func delegateLaunchConfigRoot() string {
	if root, ok := envvars.EVENERLaunchConfigRoot.LookupEnv(); ok {
		return root
	}
	return userdirs.DefaultConfigRoot()
}

// Spawn opens the child's archive, starts its vendor session and drives the
// first run to its ending. Any failure before the vendor session is usable
// returns an error, so the controller closes resumability with spawn_failed.
func (d *acpDelegateDriver) Spawn(ctx context.Context, child acpdelegate.Child) (acpdelegate.Ending, error) {
	live, err := d.bindChild(ctx, ctx, child, false)
	if err != nil {
		if errors.Is(err, errSpawnCancelled) {
			return acpdelegate.Ending{Status: acpdelegate.OutcomeCancelled, Reason: "parent_interrupt"}, nil
		}
		return spawnFailure(err), err
	}
	return d.run(ctx, child, live)
}

// Send delivers one follow-up brief to a resident child and waits for its run
// to end, with Spawn's error contract.
func (d *acpDelegateDriver) Send(ctx context.Context, child acpdelegate.Child) (acpdelegate.Ending, error) {
	live := d.child(child.ChildID)
	if live == nil || !d.ChildLive(child.ChildID) {
		err := errors.New("acpdelegate: child has no resident vendor session")
		return spawnFailed("unavailable", err), err
	}
	live.promptMu.Lock()
	live.runArmed, live.cancelPending = true, false
	live.promptMu.Unlock()
	return d.run(ctx, child, live)
}

// Cancel ends the child's current run. The child stays resident.
func (d *acpDelegateDriver) Cancel(ctx context.Context, childID string) error {
	live, _ := d.stopHandles(childID)
	if live == nil {
		return nil
	}
	live.promptMu.Lock()
	if live.runArmed {
		live.cancelPending = true
	}
	live.promptMu.Unlock()
	return live.session.Cancel(ctx)
}

// Close tears down one child's runtime handles and retires its vendor group.
func (d *acpDelegateDriver) Close(_ context.Context, childID string) error {
	live, spawn := d.stopHandles(childID)
	switch {
	case live != nil:
		return d.retire(childID, live)
	case spawn != nil:
		<-spawn.done // The binding owns its process until it has torn it down.
		// A binding that aborted kept its handle when the close failed, so the
		// stop owns that close now.
		if live := d.child(childID); live != nil {
			return d.retire(childID, live)
		}
	}
	return nil
}

// stopHandles marks one child stopped and reports its session or its binding.
func (d *acpDelegateDriver) stopHandles(childID string) (*acpDelegateChild, *acpDelegateSpawn) {
	d.mu.Lock()
	defer d.mu.Unlock()
	live, spawn := d.children[childID], d.spawning[childID]
	if spawn != nil {
		spawn.cancel()
	}
	return live, spawn
}

// retainBindAbort registers and closes a child whose binding aborted before the
// child was admitted. A close that cannot confirm the harness exited keeps the
// handle, so a later stop or shutdown can retry it.
func (d *acpDelegateDriver) retainBindAbort(childID string, live *acpDelegateChild) {
	d.mu.Lock()
	d.children[childID] = live
	d.mu.Unlock()
	_ = d.retire(childID, live)
}

// ReconcileChild restores one child's archive through its recorded session id.
// A worker restart leaves the child's archive behind; re-opening it recovers an
// in-flight turn the previous worker never finished and materializes an archive
// a crash lost before the vendor session started. The answer is whether the
// child can take a follow-up: only a run the harness can resume keeps the
// child re-enterable.
func (d *acpDelegateDriver) openChildStore(ctx context.Context, child acpdelegate.Child) (*acpbridge.Store, error) {
	tombstoned, err := schema.SessionMetaTombstoned(d.stateDir, child.ChildSessionID)
	if err != nil {
		return nil, err
	}
	if tombstoned {
		return nil, schema.ErrSessionDeleted
	}
	return acpbridge.Open(d.stateDir, child.ChildSessionID, child.Harness, child.WorkingDir, acpbridge.WithChild(acpbridge.ChildLineage{
		ParentSessionID:      child.ParentSessionID,
		JobTreeRootSessionID: child.JobTreeRootSessionID,
		ACPHarness:           child.Harness,
		Name:                 child.Name,
	}), acpbridge.WithAdmissionContext(ctx))
}

// ReconcileChild opens one child's archive to recover any torn turn and checks
// whether its recorded vendor session supports resume. It reports whether the
// child can take a follow-up: only a run the harness can resume keeps the
// child re-enterable.
func (d *acpDelegateDriver) ReconcileChild(ctx context.Context, child acpdelegate.Child, _ bool) (bool, error) {
	if d.child(child.ChildID) != nil {
		return true, nil
	}
	// A departed worker can leave its vendor group or full-mode background
	// shell jobs alive; reap both before the archive is reopened so no stale
	// process writes while a torn turn is repaired. A deleted child still needs
	// this reap before its open is refused.
	acpbridge.ReapVendorGroup(d.stateDir, child.ChildSessionID)
	_ = agent.ReconcileLostJobs(d.stateDir, child.ChildSessionID)
	store, err := d.openChildStore(ctx, child)
	if errors.Is(err, schema.ErrSessionDeleted) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	resumable := store.SupportsResumeRecorded() && store.VendorID() != ""
	if err := store.Close(); err != nil {
		return false, err
	}
	return resumable, nil
}

// ResumeChild re-establishes a child's resident vendor session after its worker
// restarted. A failure to rebind is the typed resume_failed closure the
// controller records, never a silent follow-up to a child nobody can reach.
func (d *acpDelegateDriver) ResumeChild(ctx context.Context, child acpdelegate.Child) (bool, error) {
	if live := d.child(child.ChildID); live != nil {
		if d.ChildLive(child.ChildID) {
			return true, nil
		}
		// A handle whose harness exited can never answer a follow-up; retire it
		// so the bind below can establish a reachable session.
		if err := d.retire(child.ChildID, live); err != nil {
			return false, err
		}
	}
	// Negotiation honors the caller's deadline, but the resident session must
	// outlive the request that folded its admission: the retirement watch
	// follows the session's own exit until the worker closes every child.
	if _, err := d.bindChild(ctx, context.WithoutCancel(ctx), child, true); err != nil {
		return false, err
	}
	return true, nil
}

// bindChild opens a child's archive and binds a resident vendor session to it.
// A resumed binding resigns the archived vendor claim first, so a process from
// the previous worker can never answer for the live one.
func (d *acpDelegateDriver) bindChild(ctx, watch context.Context, child acpdelegate.Child, resume bool) (*acpDelegateChild, error) {
	startup, stop := context.WithTimeout(ctx, acpDelegateSpawnBudget)
	defer stop()
	spawn := &acpDelegateSpawn{cancel: stop, done: make(chan struct{})}
	d.mu.Lock()
	d.spawning[child.ChildID] = spawn
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(d.spawning, child.ChildID)
		d.mu.Unlock()
		close(spawn.done)
	}()
	store, err := d.openChildStore(startup, child)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*acpDelegateChild, error) {
		_ = store.Close()
		return nil, err
	}
	vendorID := ""
	if resume {
		if vendorID = store.VendorID(); vendorID == "" {
			return fail(errors.New("acpdelegate: the child has no recorded vendor session"))
		}
		acpbridge.ReapVendorGroup(d.stateDir, child.ChildSessionID)
	}
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		return fail(err)
	}
	profile, err := acpprofile.Lookup(root, child.Harness)
	if err != nil {
		return fail(d.launchFailure(ctx, acplaunch.Input{Root: root, ID: child.Harness, Env: profile.Environment(os.Environ()), WorkingDir: child.WorkingDir, Err: err}))
	}
	// The command runs under Background: a child is resident across requests.
	cmd := profile.NewCommand(context.Background(), child.WorkingDir)
	mcpServers := []acp.McpServer{}
	var (
		childFullHost   *acpFullHost
		childSurfaces   *acpMCPService
		childToolStates *acpToolStateCache
		childTasks      *taskpkg.TaskStore
		unwrapTool      func(name string, rawInput json.RawMessage) (string, json.RawMessage, bool)
		autoApprove     func(acp.RequestPermissionRequest) (acp.PermissionOptionId, bool)
		launchSpec      acpFullLaunchSpec
		promptLive      = &atomic.Bool{}
	)
	cleanupFull := func() {
		childSurfaces.Close()
		childFullHost.Close()
	}
	if d.fullMode {
		if _, adapterErr := acpFullAdapterFor(profile); adapterErr == nil {
			listenFn := d.listen
			if listenFn == nil {
				listenFn = func(lctx context.Context, network, address string) (net.Listener, error) {
					var lc net.ListenConfig
					return lc.Listen(lctx, network, address)
				}
			}
			childTasks = taskpkg.NewTaskStore(d.stateDir, child.ChildSessionID)
			if resume {
				_ = childTasks.Load()
			}
			var fullErr error
			childSurfaces, fullErr = startACPMCPService(context.Background(), listenFn, acpMCPPolicy{fullEver: true, fullRevoked: d.fullRevoked}, promptLive.Load, nil, child.WorkingDir, d.stateDir, child.ChildSessionID, childTasks, d.childEmitter(child.ChildSessionID), nil)
			if fullErr != nil {
				return fail(fullErr)
			}
			childSurfaces.bindStore(store)
			var parentMemoryProjectID string
			if meta, err := schema.LoadSessionMeta(d.stateDir, child.ParentSessionID); err == nil {
				parentMemoryProjectID = meta.Config.MemoryProjectID
			}
			var scratchTempDir string
			if resume {
				if meta, err := schema.LoadSessionMeta(d.stateDir, child.ChildSessionID); err == nil {
					scratchTempDir = meta.ScratchTempDir
				}
			}
			childFullHost, fullErr = openACPFullHost(acpFullHostOptions{
				ctx:             context.Background(),
				profile:         profile,
				cwd:             child.WorkingDir,
				stateDir:        d.stateDir,
				sessionID:       child.ChildSessionID,
				memoryProjectID: parentMemoryProjectID,
				tasks:           childTasks,
				updateMeta:      store.UpdateMeta,
				isChild:         true,
				resumed:         resume,
				treeRootID:      child.JobTreeRootSessionID,
				scratchTempDir:  scratchTempDir,
				launch:          d.fullLaunchCfg.forChild(),
				emit:            d.childEmitter(child.ChildSessionID),
				diagOut:         d.diagnosticOut,
			})
			if fullErr != nil {
				cleanupFull()
				return fail(fullErr)
			}
			if resume {
				if childMeta, err := schema.LoadSessionMeta(d.stateDir, child.ChildSessionID); err == nil {
					childFullHost.session.SyncExternalNotes(childMeta.HumanNote, childMeta.AgentNote, childMeta.SessionURLs)
					childFullHost.session.SyncExternalSkills(childMeta.Skills)
				}
			}
			childToolStates = newACPToolStateCache()
			childSurfaces.bindFullHost(childFullHost.session)
			childSurfaces.bindToolStates(childToolStates)
			unwrapTool = childFullHost.adapter.unwrapToolCall
			if !d.fullRevoked {
				autoApprove = childFullHost.adapter.autoApprovePermission
			}
			childDir, dirErr := schema.SessionDir(d.stateDir, child.ChildSessionID)
			if dirErr != nil {
				cleanupFull()
				return fail(dirErr)
			}
			var prepErr error
			launchSpec, prepErr = childFullHost.adapter.prepareLaunch(startup, cmd, profile, childDir, child.ChildSessionID, childFullHost.session.SystemPrompt(), fullHostMCPTools(childFullHost.session))
			if prepErr != nil {
				cleanupFull()
				return fail(prepErr)
			}
			mcpServers, fullErr = evenerMCPServers(childSurfaces)
			if fullErr != nil {
				cleanupFull()
				return fail(fullErr)
			}
		}
	}
	observer := &acpDelegateObserver{store: store, autoApprove: autoApprove}
	session, err := acpclient.OpenWithOptions(startup, cmd, child.WorkingDir, vendorID, mcpServers, observer, profile.Secrets(cmd), acpclient.OpenOptions{
		SystemPrompt: launchSpec.SystemPrompt,
		SessionMeta:  launchSpec.SessionMeta,
	})
	if err != nil {
		if session != nil {
			// Open kept the handle because its close could not confirm exit, so
			// the stop owns that close.
			d.retainBindAbort(child.ChildID, &acpDelegateChild{sessionID: child.ChildSessionID, session: session, store: store, observer: observer, fullHost: childFullHost, surfaces: childSurfaces, unwrapTool: unwrapTool, promptLive: promptLive})
		} else {
			cleanupFull()
			_ = store.Close()
		}
		if errors.Is(context.Cause(startup), context.Canceled) {
			return nil, errSpawnCancelled
		}
		return nil, d.launchFailure(ctx, acplaunch.Input{Root: root, ID: child.Harness, Profile: profile, Resolved: true, Env: cmd.Env, WorkingDir: child.WorkingDir, Err: err})
	}
	reportDiagnosticFailure(d.diagnosticOut, child.Harness, acpdiag.Clear(root, child.Harness))
	if pgid, started, ok := session.ProcessIdentity(); ok {
		if err := acpbridge.SaveVendorGroup(d.stateDir, child.ChildSessionID, pgid, started); err != nil {
			_ = session.Close()
			cleanupFull()
			return fail(err)
		}
	}
	if err := store.SetVendorID(session.ID()); err != nil {
		_ = session.Close()
		cleanupFull()
		return fail(err)
	}
	if err := store.SetSupportsResume(session.SupportsResume()); err != nil {
		_ = session.Close()
		cleanupFull()
		return fail(err)
	}
	if childSurfaces != nil && d.worker != nil {
		childSurfaces.retirement = d.worker.retirement.Load()
	}
	childSurfaces.markCommitted()
	// The history hooks and the child's row must exist before any turn is
	// recorded: a subscriber that arrives first still covers the first entry.
	if d.worker != nil {
		if srv := d.worker.srv.Load(); srv != nil {
			hooks := srv.TranscriptHistoryHooks(child.ChildSessionID)
			store.SetHistoryHooks(hooks.Recorded, hooks.Published)
		}
		startData := events.SessionStartData{
			WorkingDir: child.WorkingDir,
			ACPHarness: child.Harness,
			Restored:   resume,
			State:      appwire.ThreadStatusIdle,
		}
		if childTasks != nil {
			epoch, rev := childTasks.PublicationCursor()
			startData.TaskStoreOwnerSessionID = child.ChildSessionID
			startData.TaskPublicationEpoch = epoch
			startData.TaskPublicationRevision = rev
		}
		d.worker.publishChild(child.ChildSessionID, events.New(startData))
	}
	live := &acpDelegateChild{sessionID: child.ChildSessionID, session: session, store: store, observer: observer, fullHost: childFullHost, surfaces: childSurfaces, toolStates: childToolStates, unwrapTool: unwrapTool, promptLive: promptLive, runArmed: !resume}
	d.mu.Lock()
	if startup.Err() != nil {
		d.mu.Unlock()
		d.retainBindAbort(child.ChildID, live)
		return nil, errSpawnCancelled
	}
	d.children[child.ChildID] = live
	d.mu.Unlock()
	go d.retireWhenDone(watch, child.ChildID, live)
	return live, nil
}

// run starts one prompt on a resident child and classifies its ending. A run
// that outlives its deadline, or crosses one of the observation bounds, is
// cancelled through a bounded grace before the owner closes it.
func (d *acpDelegateDriver) run(ctx context.Context, child acpdelegate.Child, live *acpDelegateChild) (ending acpdelegate.Ending, err error) {
	if acpDelegateBeforePrompt != nil {
		acpDelegateBeforePrompt(d, child.ChildID)
	}
	escalate := false
	defer func() {
		live.promptMu.Lock()
		live.runArmed, live.cancelPending = false, false
		live.promptMu.Unlock()
	}()
	// Escalation closes the child store via retire(), which waits for runWG.
	// Registering it outermost guarantees Flush and store.Finish complete and
	// release runWG before retire closes the store.
	defer func() {
		if escalate {
			d.escalate(child.ChildID, live)
		}
	}()
	// Adding under the registry lock keeps a retiring Wait from starting first,
	// and refusing a retired session keeps store.Begin off a closing store.
	d.mu.Lock()
	if d.children[child.ChildID] != live {
		d.mu.Unlock()
		return spawnFailed("unavailable", errors.New("acpdelegate: child session has already retired")), nil
	}
	live.runWG.Add(1)
	d.mu.Unlock()
	defer live.runWG.Done()

	capture := newACPTrailingText()
	receipt, fresh, beginErr := live.store.Begin(fmt.Sprintf("%s-run-%d", child.ChildID, child.Generation), child.Brief, nil)
	if beginErr != nil {
		return spawnFailed("unavailable", beginErr), nil
	}
	if !fresh {
		return spawnFailed("unavailable", fmt.Errorf("acpdelegate: run %s generation %d is already recorded", child.ChildID, child.Generation)), nil
	}
	updates := newACPUpdates(receipt.TurnID, d.childEmitter(child.ChildSessionID), live.store.Append)
	updates.limitObservedActivity(acpObservedActivityLimit)
	if live.unwrapTool != nil {
		updates.setToolUnwrapper(live.unwrapTool)
	}
	if live.toolStates != nil {
		live.toolStates.Reset()
		updates.setToolStateLookup(func(callID, toolName string) json.RawMessage {
			state, _ := live.toolStates.Take(callID, toolName)
			return state
		})
	}
	if live.promptLive != nil {
		live.promptLive.Store(true)
		defer live.promptLive.Store(false)
	}
	d.publishChild(child.ChildSessionID, events.New(events.ExecutionStartedData{TurnID: receipt.TurnID}))
	// The generation's archive settles with its ending, whatever path ends it,
	// and the root's subscribers see the execution end exactly once.
	defer func() {
		live.observer.end()
		status, reason := acpbridge.StatusCompleted, ending.Reason
		switch ending.Status {
		case acpdelegate.OutcomeCompleted:
		case acpdelegate.OutcomeCancelled:
			status = acpbridge.StatusInterrupted
		default:
			status = acpbridge.StatusFailed
		}
		if flushErr := updates.Flush(); flushErr != nil {
			status, reason = acpbridge.StatusUncertain, flushErr.Error()
		}
		if finishErr := live.store.Finish(receipt.TurnID, status, reason); finishErr != nil {
			status, reason = acpbridge.StatusUncertain, finishErr.Error()
		}
		if status == acpbridge.StatusUncertain && ending.Status == acpdelegate.OutcomeCompleted {
			ending.Status, ending.Reason, ending.Error = acpdelegate.OutcomeFailed, "unavailable", reason
		}
		d.publishChild(child.ChildSessionID, events.New(events.ExecutionEndedData{TurnID: receipt.TurnID, Status: acpWireTurnStatus(status)}))
	}()
	breach := make(chan acpBreach, 1)
	live.observer.begin(capture, updates, breach)
	var childStartupContexts []string
	if live.fullHost != nil && !d.fullRevoked {
		live.fullHost.session.PrepareExternalSessionStart(ctx)
		var stopReason string
		childStartupContexts, stopReason = live.fullHost.session.TakeExternalStartupContext()
		if stopReason != "" {
			return acpdelegate.Ending{
				Status: acpdelegate.OutcomeFailed,
				Reason: "session_start_hook_stopped",
				Error:  stopReason,
			}, nil
		}
	}
	var (
		results  <-chan acpclient.PromptResult
		startErr error
		canceled bool
	)
	startPrompt := func(notices []agent.ExternalNotification) error {
		parts := make([]string, 0, len(childStartupContexts)+len(notices)+1)
		for _, text := range childStartupContexts {
			if trimmed := strings.TrimSpace(text); trimmed != "" {
				parts = append(parts, trimmed)
			}
		}
		for _, note := range notices {
			if text := strings.TrimSpace(note.Text); text != "" {
				parts = append(parts, text)
			}
		}
		parts = append(parts, child.Brief)
		promptText := strings.Join(parts, "\n\n")
		live.promptMu.Lock()
		if live.cancelPending {
			live.cancelPending = false
			live.promptMu.Unlock()
			canceled = true
			return errSpawnCancelled
		}
		results, startErr = live.session.StartPrompt(ctx, promptText)
		live.promptMu.Unlock()
		return startErr
	}
	if childHost := d.liveChildFullHost(child.ChildSessionID); childHost != nil {
		_ = childHost.DrainExternalNotificationsBatch(startPrompt)
	} else {
		_ = startPrompt(nil)
	}
	if canceled {
		return acpdelegate.Ending{Status: acpdelegate.OutcomeCancelled, Reason: "parent_interrupt"}, nil
	}
	if startErr != nil {
		return acpdelegate.Ending{Status: acpdelegate.OutcomeFailed, Reason: "unavailable", Error: startErr.Error()}, nil //nolint:nilerr // a failed prompt start is a classified Ending the controller journals, not an operational error
	}
	deadline := time.NewTimer(acpDelegateRunDeadline)
	defer deadline.Stop()
	var (
		crossed  acpBreach
		result   acpclient.PromptResult
		settled  bool
		timedOut bool
	)
	select {
	case result = <-results:
		settled = true
	case crossed = <-breach:
	case <-deadline.C:
		timedOut = true
	case <-ctx.Done():
		return acpdelegate.Ending{Status: acpdelegate.OutcomeFailed, Reason: "unavailable", Error: ctx.Err().Error()}, nil
	}
	if settled {
		return d.classify(child.ChildID, live, capture, result), nil
	}
	// The child gets one bounded chance to end the run from a cancel. A child
	// that will not answer is closed rather than left running unattended.
	grace, stop := context.WithTimeout(context.WithoutCancel(ctx), acpDelegateCancelGrace)
	cancelErr := live.session.Cancel(grace)
	if cancelErr == nil {
		select {
		case result = <-results:
			settled = true
		case <-grace.Done():
		}
	}
	stop()
	capture.Freeze()
	text, truncated := capture.Result()
	if crossed == breachNone && settled && (!timedOut || (result.Err == nil && result.Reason == acp.StopReasonEndTurn)) {
		return d.classify(child.ChildID, live, capture, result), nil
	}
	if !settled {
		escalate = true
	}
	if crossed != breachNone {
		ending := breachEnding(crossed)
		ending.Text, ending.Truncated = text, truncated
		return ending, nil
	}
	return acpdelegate.Ending{
		Status:    acpdelegate.OutcomeCancelled,
		Reason:    "acp_deadline",
		Text:      text,
		Truncated: truncated,
		Error:     "the run exceeded its deadline",
	}, nil
}

// classify names the ending of a settled run.
func (d *acpDelegateDriver) classify(childID string, live *acpDelegateChild, capture *acpTrailingText, result acpclient.PromptResult) acpdelegate.Ending {
	capture.Freeze()
	text, truncated := capture.Result()
	ending := acpdelegate.Ending{Text: text, Truncated: truncated}
	if result.Err != nil {
		ending.Status = acpdelegate.OutcomeFailed
		ending.Reason = "unavailable"
		if errors.Is(result.Err, acpclient.ErrAuthenticationRequired) {
			ending.Reason = "auth"
		}
		if !live.session.SupportsResume() && (exited(live.session.TransportDone()) || exited(live.session.Done())) {
			// An unexpected exit spends the resume opportunity only for a
			// harness that never offered one.
			d.markCloseReason(childID, "no_resume")
		}
		ending.Error = result.Err.Error()
		return ending
	}
	switch result.Reason {
	case acp.StopReasonEndTurn:
		ending.Status = acpdelegate.OutcomeCompleted
	case acp.StopReasonMaxTokens:
		ending.Status, ending.Reason = acpdelegate.OutcomeFailed, "acp_max_tokens"
	case acp.StopReasonMaxTurnRequests:
		ending.Status, ending.Reason = acpdelegate.OutcomeFailed, "acp_max_turn_requests"
	case acp.StopReasonRefusal:
		ending.Status, ending.Reason = acpdelegate.OutcomeFailed, "refusal"
	case acp.StopReasonCancelled:
		// A run the vendor reports cancelled ended because its owner asked:
		// the parent's interrupt or stop reached the child. The surface owns the
		// child afterwards, so the ending is a cancelled run and not a failure.
		ending.Status, ending.Reason = acpdelegate.OutcomeCancelled, "parent_interrupt"
	default:
		ending.Status, ending.Reason = acpdelegate.OutcomeFailed, "unavailable"
	}
	return ending
}

// breachEnding names the ending a crossed observation bound requires: an
// activity breach is a cancelled run, an item breach is an unavailable one.
func breachEnding(kind acpBreach) acpdelegate.Ending {
	if kind == breachItemLimit {
		return acpdelegate.Ending{Status: acpdelegate.OutcomeFailed, Reason: "unavailable", Error: errACPItemLimit.Error()}
	}
	return acpdelegate.Ending{Status: acpdelegate.OutcomeCancelled, Reason: "observed_activity_limit", Error: errACPObservedActivityLimit.Error()}
}

// escalate closes a child that did not answer its cancel, so a stalled vendor
// never outlives the run that owned it.
func (d *acpDelegateDriver) escalate(childID string, live *acpDelegateChild) {
	if !live.session.SupportsResume() {
		d.markCloseReason(childID, "no_resume")
	}
	_ = d.retire(childID, live)
}

func exited(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// markCloseReason records a closure a completed run requires for facts only the
// driver holds, for the controller to put in the run's settlement batch.
func (d *acpDelegateDriver) markCloseReason(childID, reason string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reasons[childID] = reason
}

// CloseReason reports and clears the closure the child's last run required.
func (d *acpDelegateDriver) CloseReason(childID string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	reason := d.reasons[childID]
	delete(d.reasons, childID)
	return reason
}

// retireWhenDone releases a child's handles once its process exits or the
// worker shuts down, so no child process outlives the session that owns it.
func (d *acpDelegateDriver) retireWhenDone(ctx context.Context, childID string, live *acpDelegateChild) {
	select {
	case <-ctx.Done():
	case <-live.session.Done():
	}
	_ = d.retire(childID, live)
}

// retire closes one child, retrying on every call until a close confirms the
// harness exited. The archive store closes exactly once regardless of the
// close's outcome, so a failed close cannot leak it. A confirmed close retires
// the vendor-group claim and drops the resident handle; a close that could not
// confirm exit keeps both, so a later stop or shutdown can try again.
func (d *acpDelegateDriver) retire(childID string, live *acpDelegateChild) error {
	live.retireMu.Lock()
	defer live.retireMu.Unlock()
	closeSession := d.closeSession
	if closeSession == nil {
		closeSession = (*acpclient.Session).Close
	}
	closeErr := closeSession(live.session)
	if closeErr == nil {
		acpbridge.RetireVendorGroup(d.stateDir, live.sessionID)
		d.mu.Lock()
		if d.children[childID] == live {
			delete(d.children, childID)
		}
		d.mu.Unlock()
	}
	live.once.Do(func() {
		// Wait for any active prompt goroutine (unblocked by session.Close) to
		// flush observations and settle acp.json before closing the store.
		live.runWG.Wait()
		live.surfaces.Close()
		// Detach live.fullHost under d.mu before closing it so activity and
		// job-inspection lookups never observe a closed child session even
		// when closeSession failed and kept live in d.children for retry.
		d.mu.Lock()
		childHost := live.fullHost
		live.fullHost = nil
		d.mu.Unlock()
		childHost.Close()
		live.storeErr = live.store.Close()
		if d.worker != nil && !d.worker.shuttingDown.Load() {
			d.worker.publishChild(live.sessionID, events.New(events.SessionEndData{}))
		}
	})
	return errors.Join(closeErr, live.storeErr)
}

// closeAll synchronously retires every resident child, so a serve root returns
// only after its children's processes and archives are closed.
func (d *acpDelegateDriver) closeAll() {
	d.mu.Lock()
	spawns := slices.Collect(maps.Values(d.spawning))
	for _, spawn := range spawns {
		spawn.cancel()
	}
	d.mu.Unlock()
	for _, spawn := range spawns {
		<-spawn.done
	}
	d.mu.Lock()
	ids := slices.Collect(maps.Keys(d.children))
	d.mu.Unlock()
	for _, id := range ids {
		if live := d.child(id); live != nil {
			_ = d.retire(id, live)
		}
	}
}

func (d *acpDelegateDriver) child(childID string) *acpDelegateChild {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.children[childID]
}

// ChildLive reports whether the driver still holds the child's resident vendor
// session. A child retired outside its settlement answers false, so the
// controller resumes it instead of sending to a session nobody holds.
func (d *acpDelegateDriver) ChildLive(childID string) bool {
	return d.child(childID).live()
}

func (child *acpDelegateChild) live() bool {
	return child != nil && !exited(child.session.TransportDone()) && !exited(child.session.Done())
}

// publishChild records one hosted child's event on the root that serves it.
func (d *acpDelegateDriver) publishChild(threadID string, event events.SessionEvent) {
	if d.worker != nil {
		d.worker.publishChild(threadID, event)
	}
}

// childEmitter routes one run's observed events onto its child's own thread,
// while forwarding root-targeted SessionActivityChanged invalidations onto the
// root worker's stream so subtree activity subscribers refresh live.
func (d *acpDelegateDriver) childEmitter(threadID string) func(events.SessionEvent) {
	return func(event events.SessionEvent) {
		if d.worker != nil && event.Kind == events.EventSessionActivityChanged {
			if data, ok := event.Data.(events.SessionActivityChangedData); ok && data.ThreadID == d.worker.id {
				d.worker.emit(event)
				return
			}
		}
		d.publishChild(threadID, event)
	}
}

// publishChild projects one hosted child's session event onto this root's
// AppWire view: a child has no daemon of its own, so its live stream is the
// root's.
func (w *acpWorker) publishChild(threadID string, event events.SessionEvent) {
	if threadID == "" {
		return
	}
	event.SessionID = threadID
	if srv := w.srv.Load(); srv != nil {
		srv.RecordDescendantAppEvent(w.id, event)
	}
}

// publishDelegateTransition pushes one child transition to the root's
// subscribers: the delegate projection a manager reads and the scoped activity
// invalidation its open collections need.
func (w *acpWorker) publishDelegateTransition(data events.DelegateUpdatedData) {
	srv := w.srv.Load()
	if srv == nil {
		return
	}
	update := events.New(data)
	update.SessionID = w.id
	srv.RecordAppEvent(update)
	change := events.New(events.SessionActivityChangedData{
		ThreadID:  w.id,
		SessionID: w.id,
		Resources: []appwire.SessionActivityResource{appwire.SessionActivityResourceSummary, appwire.SessionActivityResourceDelegates},
	})
	change.SessionID = w.id
	srv.RecordAppEvent(change)
}

// liveChildFullHost returns the live ToolsOnly *agent.Session for a resident
// delegated child identified by its ChildSessionID, or nil if none is resident.
func (d *acpDelegateDriver) liveChildFullHost(sessionID string) *agent.Session {
	if d == nil || sessionID == "" {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, live := range d.children {
		if live != nil && live.sessionID == sessionID && live.fullHost != nil {
			return live.fullHost.session
		}
	}
	return nil
}

// liveChildFullHosts snapshots all currently resident full-mode child sessions.
func (d *acpDelegateDriver) liveChildFullHosts() []*agent.Session {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []*agent.Session
	for _, live := range d.children {
		if live != nil && live.fullHost != nil {
			out = append(out, live.fullHost.session)
		}
	}
	return out
}

func (w *acpWorker) liveChildFullHostSession(sessionID string) *agent.Session {
	return w.driver.liveChildFullHost(sessionID)
}

// liveJobOwnerSession finds which live ToolsOnly session (root or resident
// full-mode delegated child) owns jobID.
func (w *acpWorker) liveJobOwnerSession(jobID string) *agent.Session {
	if w.fullHost != nil {
		if _, found, _ := w.fullHost.session.JobGet(jobID); found {
			return w.fullHost.session
		}
	}
	for _, child := range w.driver.liveChildFullHosts() {
		if _, found, _ := child.JobGet(jobID); found {
			return child
		}
	}
	return nil
}

// persistedChildSessionIDs returns the ChildSessionIDs recorded in this root's
// delegate controller, used as a fallback for retired/history-only job lookups.
func (w *acpWorker) persistedChildSessionIDs() []string {
	controller := w.delegates.Load()
	if controller == nil {
		return nil
	}
	var ids []string
	for _, child := range controller.Children() {
		if ref, err := appwire.ParseRef(child.ThreadRef); err == nil && ref.ThreadID != "" {
			ids = append(ids, ref.ThreadID)
		}
	}
	return ids
}

// jobGet answers evener/jobs/get across the live full-mode root, any live
// full-mode delegated child, and persisted disk journals (for retired children
// or history-only resumed roots).
func (w *acpWorker) jobGet(jobID string) (appwire.JobActivityJob, bool, error) {
	if w.fullHost != nil {
		if job, found, err := w.fullHost.session.JobGet(jobID); found || (err != nil && !agent.IsJobStoreClosed(err)) {
			return job, found, err
		}
	}
	for _, child := range w.driver.liveChildFullHosts() {
		if job, found, err := child.JobGet(jobID); found || (err != nil && !agent.IsJobStoreClosed(err)) {
			return job, found, err
		}
	}
	if job, found, err := agent.LoadSessionJobGet(w.stateDir, w.id, jobID, nil); found || err != nil {
		return job, found, err
	}
	for _, childID := range w.persistedChildSessionIDs() {
		if job, found, err := agent.LoadSessionJobGet(w.stateDir, childID, jobID, nil); found || err != nil {
			return job, found, err
		}
	}
	return appwire.JobActivityJob{}, false, nil
}

// jobOutputPage answers evener/jobs/output across the live full-mode root, any
// live full-mode delegated child, and persisted disk logs.
func (w *acpWorker) jobOutputPage(jobID string, beforeBytes *int64, maxBytes int64) (appwire.JobOutputPage, bool, error) {
	if w.fullHost != nil {
		if page, found, err := w.fullHost.session.JobOutputPage(jobID, beforeBytes, maxBytes); found || (err != nil && !agent.IsJobStoreClosed(err)) {
			return page, found, err
		}
	}
	for _, child := range w.driver.liveChildFullHosts() {
		if page, found, err := child.JobOutputPage(jobID, beforeBytes, maxBytes); found || (err != nil && !agent.IsJobStoreClosed(err)) {
			return page, found, err
		}
	}
	if page, found, err := agent.LoadSessionJobOutputPage(w.stateDir, w.id, jobID, beforeBytes, maxBytes, nil); found || err != nil {
		return page, found, err
	}
	for _, childID := range w.persistedChildSessionIDs() {
		if page, found, err := agent.LoadSessionJobOutputPage(w.stateDir, childID, jobID, beforeBytes, maxBytes, nil); found || err != nil {
			return page, found, err
		}
	}
	return appwire.JobOutputPage{}, false, nil
}

// installActivityHooks answers the four session-activity routes and the
// thread-list tally on this ACP root. When a live full-mode root host exists,
// it serves both root and delegated-child activity through the shared root
// index with live runtime lookup for resident children; cold threads fall back
// to retained state on disk.
func (w *acpWorker) installActivityHooks(srv *server.Server) {
	srv.SetThreadActivityReadFunc(func(ctx context.Context, params appwire.SessionActivityReadParams) (appwire.SessionActivitySummary, error) {
		id, err := w.activitySessionID(params.Ref)
		if err != nil {
			return appwire.SessionActivitySummary{}, err
		}
		var summary appwire.SessionActivitySummary
		if w.fullHost != nil {
			summary, err = w.fullHost.session.ActivitySummary(ctx, params)
		} else {
			summary, err = agent.LoadSessionActivitySummary(ctx, w.stateDir, id, params)
		}
		if err != nil {
			return appwire.SessionActivitySummary{}, err
		}
		if controller := w.delegates.Load(); controller != nil {
			summary.Delegates = appwire.SessionActivityCounts{Known: true}
			if id == w.id {
				summary.Delegates = controller.SummaryCounts()
			}
			// Live counts can be ahead of the retained list. Only an empty
			// active set proves a prefix without the current creation order.
			summary.ActiveDelegatePrefix = nil
			if summary.Delegates.Active == 0 {
				summary.ActiveDelegatePrefix = new(int)
			}
		}
		return summary, nil
	})
	srv.SetThreadDelegatesListFunc(func(ctx context.Context, params appwire.SessionActivityListParams) (appwire.SessionDelegatesResponse, error) {
		id, err := w.activitySessionID(params.Ref)
		if err != nil {
			return appwire.SessionDelegatesResponse{}, err
		}
		return agent.LoadSessionActivityDelegates(ctx, w.stateDir, id, params)
	})
	srv.SetThreadJobsListFunc(func(ctx context.Context, params appwire.SessionActivityListParams) (appwire.SessionJobsResponse, error) {
		id, err := w.activitySessionID(params.Ref)
		if err != nil {
			return appwire.SessionJobsResponse{}, err
		}
		if w.fullHost != nil {
			return w.fullHost.session.ListActivityJobs(ctx, params)
		}
		return agent.LoadSessionActivityJobs(ctx, w.stateDir, id, params)
	})
	srv.SetThreadWatchesListFunc(func(ctx context.Context, params appwire.SessionActivityListParams) (appwire.SessionWatchesResponse, error) {
		id, err := w.activitySessionID(params.Ref)
		if err != nil {
			return appwire.SessionWatchesResponse{}, err
		}
		if w.fullHost != nil {
			return w.fullHost.session.ListActivityWatches(ctx, params)
		}
		return agent.LoadSessionActivityWatches(ctx, w.stateDir, id, params)
	})
	if controller := w.delegates.Load(); controller != nil {
		srv.SetSubagentTallyFunc(func() (appwire.SubagentTally, bool) {
			counts := controller.SummaryCounts()
			return appwire.SubagentTally{Running: counts.Active, Failed: counts.Failed, Done: counts.Completed}, true
		})
	}
}

// activitySessionID resolves one activity ref to the saved session it names.
func (w *acpWorker) activitySessionID(ref string) (string, error) {
	parsed, err := appwire.ParseRef(strings.TrimSpace(ref))
	if err != nil {
		return "", appwire.InvalidParams(err.Error())
	}
	if parsed.SourceID != appwire.LocalSourceID {
		return "", appwire.SessionUnavailable("source not found: " + parsed.SourceID)
	}
	return parsed.ThreadID, nil
}

// spawnFailed classifies a pre-vendor-session failure; the error is what tells
// the controller to close resumability.
func spawnFailed(reason string, err error) acpdelegate.Ending {
	return acpdelegate.Ending{Status: acpdelegate.OutcomeFailed, Reason: reason, Error: err.Error()}
}

// spawnFailure settles a failed start. A classified launch failure carries its
// class as the reason and the diagnostic's Summary tier as the text, which
// holds no harness output, PATH, account or env names; anything else is
// unavailable.
func spawnFailure(err error) acpdelegate.Ending {
	diagnostic, ok := acplaunch.DiagnosticOf(err)
	if !ok {
		return spawnFailed("unavailable", err)
	}
	return acpdelegate.Ending{
		Status: acpdelegate.OutcomeFailed,
		Reason: string(diagnostic.Class),
		Error:  acpdiag.Render(diagnostic.Summary()),
	}
}

// launchFailure files why a child's harness failed to launch in its profile's
// history and returns err, wrapped with the diagnostic when one was built.
func (d *acpDelegateDriver) launchFailure(ctx context.Context, in acplaunch.Input) error {
	diagnostic, ok := d.recordLaunchFailure(ctx, in)
	return acplaunch.WithDiagnostic(in.Err, diagnostic, ok)
}

// recordLaunchFailure files why a child's harness failed to launch in its
// profile's history. A failure to file it never changes the spawn's outcome.
func (d *acpDelegateDriver) recordLaunchFailure(ctx context.Context, in acplaunch.Input) (acpdiag.Diagnostic, bool) {
	in.Launcher = acpdiag.LauncherDelegate
	return recordLaunchDiagnostic(ctx, d.diagnosticOut, in)
}

// missingProgramNextStep names the program a registered harness needs and
// where to install it, the same step a program_missing diagnostic gives. It is
// empty unless the harness is enabled and missing a program: installing one
// for a harness that is not enabled would not admit it.
func missingProgramNextStep(harness string, entry acpprofile.InventoryEntry) string {
	if !entry.Registered || entry.Missing == nil {
		return ""
	}
	return acpdiag.NextStep(acpdiag.Diagnostic{ID: harness, Class: acpdiag.ClassProgramMissing, Resolution: acpdiag.ResolutionFrom(entry)})
}
