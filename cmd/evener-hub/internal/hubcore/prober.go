package hubcore

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/execsupport/componentlog"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/rendezvous"
)

// StatusProber checks daemon liveness through its typed AppWire thread
// snapshots. The roster probes every daemon every few seconds, so the
// prober pools one connection per daemon (keyed by endpoint and hub token)
// and reuses it across probes instead of dialing a fresh WebSocket per
// status read. A pooled connection that died between probes (daemon
// restart, idle close) is dropped and re-dialed once before the probe
// reports anything: a dead pooled connection must not read as a dead
// daemon.
type StatusProber struct {
	Timeout time.Duration
	client  *http.Client
	// identity verifies the process behind an entry before a token-bearing
	// dial. Nil uses the host's process identity.
	identity func(rendezvous.Entry) ProcessIdentity

	poolMu sync.Mutex
	// pooled is lazily initialized: the prober is constructed by value.
	pooled map[probePoolKey]*pooledProbeConn
}

// probePoolKey identifies one daemon's connection: its endpoint and the
// hub token its rendezvous file carries, plus the PID and protocol that
// identify the daemon instance itself. A replaced daemon — new PID, new
// protocol, new token — never inherits its predecessor's pool entry, and
// every identity rewrite forces the fresh dial whose Initialize handshake
// is what discovers a protocol mismatch.
type probePoolKey struct {
	endpoint string
	token    string
	pid      int
	protocol string
}

type pooledProbeConn struct {
	// transport is the interface the pool acts on — it only ever closes
	// these — so a probe's dial can pool any AppWire transport.
	transport appwire.Transport
	client    *appwire.Client
	// lifetime cancels the client's Start context: the keepalive and read
	// loop it owns stop when the pool retires the connection, so a
	// deliberately discarded connection never logs a ping failure.
	lifetime context.CancelFunc
	lastUse  time.Time
}

// retireProbeConn stops a connection the pool no longer wants, off every
// caller's path: the keepalive is canceled first so a deliberately
// discarded connection never logs a ping failure, and a stalled peer can
// hold the WebSocket close handshake for five seconds, so neither the cancel
// nor the close waits in a probe or in cleanup.
func retireProbeConn(conn *pooledProbeConn) {
	go func() {
		if conn.lifetime != nil {
			conn.lifetime()
		}
		_ = conn.transport.Close()
	}()
}

// probePoolCapacity bounds the pool. A cleanly retired daemon is never
// probed again, so nothing fails its pooled connection: the keepalive's
// failed ping closes a dead peer's socket, and entries that stop being
// used are evicted oldest-first once a new daemon needs the slot.
const probePoolCapacity = 128

// hubLog labels this package's operational diagnostics with the hub component.
// A probe connection's keepalive teardown rides the same sink; the hub is a
// plain daemon, never a TUI rendering over an interactive terminal, so its own
// stderr is a safe destination (issue #783).
var hubLog = componentlog.New("hub")

// Probe implements Prober.
func (p *StatusProber) Probe(entry rendezvous.Entry) ProbeResult {
	timeout := p.Timeout
	if timeout == 0 {
		timeout = 500 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	key := probePoolKey{endpoint: entry.Endpoint, token: entry.HubToken, pid: entry.PID, protocol: entry.Protocol}
	if conn := p.takePooled(key); conn != nil {
		result, stale := probeConversation(entry, conn.client, deadline)
		if !stale {
			return result
		}
		// The daemon's side of this connection went away between probes.
		// Drop it and let a fresh dial decide — never report the pool's
		// death as the daemon's. The dead attempt does not charge the
		// re-dial: a silently lost connection can consume the whole budget
		// waiting for an answer that never comes, and the replacement dial
		// needs one of its own to reach the daemon.
		p.dropPooled(key, conn)
		deadline = time.Now().Add(timeout)
	}
	transport, appClient, lifetime, fallback := p.dialDaemon(entry, deadline)
	if transport == nil {
		return fallback
	}
	result, stale := probeConversation(entry, appClient, deadline)
	if stale {
		// A fresh connection failing at transport level is a real miss.
		retireProbeConn(&pooledProbeConn{transport: transport, lifetime: lifetime})
		return ProbeResult{}
	}
	p.rememberPooled(key, &pooledProbeConn{transport: transport, client: appClient, lifetime: lifetime, lastUse: time.Now()})
	return result
}

// dialDaemon dials a fresh daemon connection and completes the AppWire
// handshake. A protocol mismatch is a positive answer — the daemon answered
// with an incompatible version — and is returned as the restart-required
// row with nil transports, so the caller reports it without probing further;
// the mismatching connection is closed rather than pooled, because every
// probe against it must re-Initialize to see the mismatch again. A dial or
// handshake failure returns the zero row the same way. A non-nil transport
// is the caller's to own, with the lifetime cancel that stops the client's
// keepalive when the connection is retired.
func (p *StatusProber) dialDaemon(entry rendezvous.Entry, deadline time.Time) (*appwire.WSTransport, *appwire.Client, context.CancelFunc, ProbeResult) {
	if entry.HubToken != "" {
		identity := p.identity
		if identity == nil {
			identity = func(entry rendezvous.Entry) ProcessIdentity {
				switch daemonprocess.IdentifyDial(entry) {
				case daemonprocess.IdentityOwner:
					return ProcessOwnsEntry
				case daemonprocess.IdentityNotOwner:
					return ProcessNotOwner
				}
				return ProcessIdentityUnknown
			}
		}
		if identity(entry) != ProcessOwnsEntry {
			return nil, nil, nil, ProbeResult{}
		}
	}
	client := p.client
	if client == nil {
		client = &http.Client{Timeout: time.Until(deadline)}
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	header := http.Header{}
	SetDaemonAuthorization(header, entry.HubToken)
	transport, err := appwire.DialWebSocketWithHeaders(ctx, entry.Endpoint, client, header)
	if err != nil {
		return nil, nil, nil, ProbeResult{}
	}
	appClient := appwire.NewClient(transport)
	appClient.SetLogger(hubLog)
	// The pool owns the connection's lifetime: the keepalive runs until the
	// pool retires the connection, and the deadline bounds each conversation
	// below.
	lifetime, stopKeepalive := context.WithCancel(context.Background())
	appClient.Start(lifetime)
	if _, err := appClient.Initialize(ctx, appwire.InitializeParams{ClientInfo: appwire.ClientInfo{Name: "evener-hub"}}); err != nil {
		var wire appwire.WireError
		var mismatch appwire.ProtocolVersionMismatchError
		if errors.As(err, &mismatch) ||
			(entry.Protocol != "" && entry.Protocol != appwire.ProtocolVersion &&
				errors.As(err, &wire) && wire.Code == appwire.CodeInvalidRequest) {
			id := entry.SessionID
			if id == "" {
				id = entry.ThreadID
			}
			retireProbeConn(&pooledProbeConn{transport: transport, lifetime: stopKeepalive})
			if id != "" {
				return nil, nil, nil, ProbeResult{SessionID: id, Status: appwire.ThreadStatusRestartRequired, ProtocolMismatch: true, OK: true}
			}
		}
		retireProbeConn(&pooledProbeConn{transport: transport, lifetime: stopKeepalive})
		return nil, nil, nil, ProbeResult{}
	}
	return transport, appClient, stopKeepalive, ProbeResult{}
}

// probeConversation runs the typed probe conversation over a live client:
// one status-only thread list, the root read an unnamed entry needs, and
// the daemon lifecycle read. stale reports that the thread list failed at
// transport level — the connection is gone — so a caller reusing a pooled
// connection should drop it and re-dial before believing the miss; a wire
// error is an answer the daemon delivered over a healthy connection, and
// keeps the probe's usual zero result.
func probeConversation(entry rendezvous.Entry, appClient *appwire.Client, deadline time.Time) (ProbeResult, bool) {
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	listResponse, err := appClient.ThreadList(ctx, appwire.ThreadListParams{IncludeSubagents: true, StatusOnly: true})
	if err != nil {
		// A wire error is the daemon's answer. A dead connection produces one
		// the client synthesized — appwire.IsTransportFailure — and any other
		// error never reached an answer either; both mean the connection is
		// gone, not the daemon.
		if _, answered := errors.AsType[appwire.WireError](err); !answered || appwire.IsTransportFailure(err) {
			return ProbeResult{}, true
		}
		return ProbeResult{}, false
	}
	// The read, when there is one, follows the list: a retained delegate can be
	// resumed between them, and taking the child projection first means a later
	// running lifecycle cannot be mistaken for stale active work.
	rootID, ok := probeRootSessionID(ctx, appClient, entry)
	if !ok {
		return ProbeResult{}, false
	}

	// ThreadList carries the root and descendants from one projection cut, so
	// the probe uses the listed root: its diagnostics and the child projections
	// cannot then come from different snapshots. A list with no row for the
	// root's session is another daemon's answer.
	var listedRoot *appwire.Thread
	seen := make(map[string]bool)
	var runningSubagentIDs []string
	var runningSubagentStates map[string]string
	var childWatches map[string][]appwire.EvenerWatchInfo
	var childQuotaWaits map[string]*appwire.ThreadFailure
	for i := range listResponse.Data {
		thread := listResponse.Data[i]
		if statusThreadID(thread) == rootID && strings.TrimSpace(thread.ID) != "" {
			if listedRoot == nil {
				listedRoot = &listResponse.Data[i]
			}
			continue
		}
		if thread.Status.Type == appwire.ThreadStatusClosed {
			continue
		}
		id := statusThreadID(thread)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		runningSubagentIDs = append(runningSubagentIDs, id)
		if state := strings.TrimSpace(thread.Status.Type); state != "" {
			if runningSubagentStates == nil {
				runningSubagentStates = make(map[string]string)
			}
			runningSubagentStates[id] = state
		}
		// Each child thread now carries its own watches in its diagnostics (the
		// daemon samples them on read). Record them per child so the tree can
		// attach them to the child's row; a child with none stays absent, which
		// the tree reads as "no watches".
		if watches := diagnosticsWatches(thread.Evener.Diagnostics); len(watches) > 0 {
			if childWatches == nil {
				childWatches = make(map[string][]appwire.EvenerWatchInfo)
			}
			childWatches[id] = append([]appwire.EvenerWatchInfo(nil), watches...)
		}
		// A child whose model call waits out a usage limit carries the
		// limit's summary with its resume time (the daemon attaches it to the
		// child's list row).
		if failure := thread.Evener.Failure; failure != nil && failure.ResumesAt > 0 {
			if childQuotaWaits == nil {
				childQuotaWaits = make(map[string]*appwire.ThreadFailure)
			}
			childQuotaWaits[id] = appwire.CloneThreadFailure(failure)
		}
	}
	if listedRoot == nil {
		return ProbeResult{}, false
	}
	root := *listedRoot

	delegateStates := subagentStatesFromDelegates(root.Evener.Diagnostics)
	for _, id := range runningSubagentIDs {
		// A finished delegate whose notification turn waits out a usage limit
		// is working although its lifecycle reads idle: its quota summary
		// says so, and its row keeps its own active status.
		if delegateStates[id] == appwire.ThreadStatusIdle && childQuotaWaits[id] == nil {
			if runningSubagentStates == nil {
				runningSubagentStates = make(map[string]string)
			}
			runningSubagentStates[id] = appwire.ThreadStatusIdle
		}
	}
	slices.Sort(runningSubagentIDs)

	// Lifecycle status is the explicit typed input to retirement UI: a
	// detached control read that never marks activity. A failed lifecycle
	// probe (older daemon, mid-restart race) clears current capability — it
	// never changes process ownership or this probe's residency verdict.
	lifecycle, lifecycleFresh := probeDaemonLifecycle(ctx, appClient)
	result := ProbeResultFromThread(root)
	result.RunningSubagentIDs = runningSubagentIDs
	result.RunningSubagentStates = runningSubagentStates
	result.ChildWatches = childWatches
	result.ChildQuotaWaits = childQuotaWaits
	result.Lifecycle = lifecycle
	result.LifecycleFresh = lifecycleFresh
	result.OK = true
	return result, false
}

// takePooled returns the daemon's pooled connection, or nil when it has
// none. Taking one stamps its last use under the take's own lock, so
// eviction order tracks use without a second lock round-trip per probe.
// The connection is used without the pool lock held: the AppWire client
// multiplexes concurrent requests over one transport.
func (p *StatusProber) takePooled(key probePoolKey) *pooledProbeConn {
	p.poolMu.Lock()
	defer p.poolMu.Unlock()
	conn := p.pooled[key]
	if conn != nil {
		conn.lastUse = time.Now()
	}
	return conn
}

// dropPooled removes a connection that died mid-probe, without touching a
// replacement another probe already pooled under the same key, and closes
// the one it drops: a healthy-but-dropped connection's keepalive keeps
// pinging a live peer forever, so the pool never abandons an open socket.
// The close runs detached from the mutex and from the caller — a stalled
// peer can hold the close handshake for seconds, and neither another
// probe's take nor this probe's replacement dial should wait for it.
func (p *StatusProber) dropPooled(key probePoolKey, conn *pooledProbeConn) {
	p.poolMu.Lock()
	if p.pooled[key] != conn {
		p.poolMu.Unlock()
		return
	}
	delete(p.pooled, key)
	p.poolMu.Unlock()
	retireProbeConn(conn)
}

// rememberPooled adds a freshly dialed connection. A concurrent probe may
// have pooled its own connection for the same key first — the first one
// pooled wins and the redundant connection is closed, which is safe
// because the prober always finishes its conversation before offering the
// connection to the pool, so the redundant one has no caller left. Over
// capacity, the least recently used entries are evicted — their transports
// closed — until the new one fits; the probe conversations that took them
// have finished, and a probe holding an evicted connection mid-conversation
// re-dials on its next attempt.
func (p *StatusProber) rememberPooled(key probePoolKey, conn *pooledProbeConn) {
	p.poolMu.Lock()
	if p.pooled == nil {
		p.pooled = make(map[probePoolKey]*pooledProbeConn, 1)
	}
	if existing := p.pooled[key]; existing != nil {
		p.poolMu.Unlock()
		// First pooled wins.
		retireProbeConn(conn)
		return
	}
	var evicted []*pooledProbeConn
	for len(p.pooled) >= probePoolCapacity {
		var oldestKey probePoolKey
		var oldestConn *pooledProbeConn
		first := true
		for k, c := range p.pooled {
			if first || c.lastUse.Before(oldestConn.lastUse) {
				oldestKey, oldestConn, first = k, c, false
			}
		}
		delete(p.pooled, oldestKey)
		evicted = append(evicted, oldestConn)
	}
	p.pooled[key] = conn
	p.poolMu.Unlock()
	for _, evictee := range evicted {
		retireProbeConn(evictee)
	}
}

// ProbeResultFromThread builds the ProbeResult fields a single thread
// projection carries, from its root row. The full probe (over its listed
// root), ReadSpawnedThread and package hub's remote tree row all read a
// thread's facts through it, so a field a row reads from the thread is set on
// every path at once instead of being listed per caller and missed on one
// (#2962, #2638). The caller adds the fields the thread row alone cannot
// answer: descendant IDs and states, child watches, the daemon lifecycle, and
// OK.
func ProbeResultFromThread(root appwire.Thread) ProbeResult {
	var subagents appwire.SubagentTally
	if root.Evener.Subagents != nil {
		subagents = *root.Evener.Subagents
	}
	// A connected hub lists the approval flag without the ACP offer itself.
	waitingOnApproval := root.Status.Type == appwire.ThreadStatusActive && !root.Evener.Crashed &&
		root.Evener.ProbeState != appwire.ThreadProbeStateRetained && slices.Contains(root.Status.ActiveFlags, appwire.ThreadActiveFlagWaitingOnApproval)
	runningJobs, completedJobs := splitNonAgentJobs(root.Evener.Diagnostics)
	return ProbeResult{
		SessionID:           statusThreadID(root),
		Name:                root.Name,
		Status:              root.Status.Type,
		ActiveTurnID:        root.Evener.ActiveTurnID,
		ActiveTurnStartedAt: root.Evener.ActiveTurnStartedAt,
		PendingAsk:          root.Evener.AskPending,
		AwaitingAnswer:      root.Evener.AwaitingAnswer,
		Manager:             root.Evener.Manager,
		PendingEscalation:   len(root.Evener.PendingEscalations) > 0 || len(root.Evener.PendingACPPermissions) > 0 || waitingOnApproval,
		PendingEscalations:  root.Evener.PendingEscalations,
		PendingQuestion:     root.Evener.PendingQuestion,
		PendingAskState:     appwire.ClonePendingAsk(root.Evener.PendingAsk),
		Failure:             root.Evener.Failure,
		// Both callers read a current-protocol daemon's own thread projection,
		// which stamps the capability set beside the status, so the caps are the
		// daemon's answer — not an approximation.
		Capabilities:      root.Evener.Capabilities,
		CapabilitiesKnown: true,
		RunningJobs:       runningJobs,
		CompletedJobs:     completedJobs,
		Watches:           diagnosticsWatches(root.Evener.Diagnostics),
		Tasks:             root.Evener.Tasks,
		Activity:          root.Evener.Activity,
		Subagents:         subagents,
		LastTurnEndedAt:   UnixMilliTime(root.Evener.LastTurnEndedAt),
		Profile:           root.Evener.Profile,
		LastMessage:       root.Evener.LastMessage,
		CurrentModel:      root.ModelProvider,
	}
}

// LiveEntryThreadFacts copies the thread-row facts a ProbeResult carries onto
// in, so every hub row that reads a thread projection fills them the same way:
// the ask flag, escalation cards, jobs, watches, turn end and tasks, beside
// the row's other summary fields. The caller keeps the fields only a local
// probe answers — Capabilities and CapabilitiesKnown — as it holds them, so a
// remote row leaves those absent. The result is a CloneLiveEntry
// copy, so the row never aliases the probe's slices or pointers. (#2638)
func LiveEntryThreadFacts(in LiveEntry, r ProbeResult) LiveEntry {
	in.probedName = r.Name
	in.Status = r.Status
	in.PendingAsk = r.PendingAsk
	in.AwaitingAnswer = r.AwaitingAnswer
	in.Manager = r.Manager
	in.PendingEscalation = r.PendingEscalation
	in.PendingEscalations = r.PendingEscalations
	in.PendingQuestion = r.PendingQuestion
	in.PendingAskState = r.PendingAskState
	in.Failure = r.Failure
	in.RunningJobs = r.RunningJobs
	in.CompletedJobs = r.CompletedJobs
	in.Watches = r.Watches
	in.Tasks = r.Tasks
	in.Activity = r.Activity
	in.Subagents = r.Subagents
	in.LastTurnEndedAt = r.LastTurnEndedAt
	in.Profile = r.Profile
	in.LastMessage = r.LastMessage
	in.CurrentModel = r.CurrentModel
	return CloneLiveEntry(in)
}

// probeRootSessionID names the session whose row in the probe's list is the
// root.
//
// The answer names the answering daemon's session, and a daemon keeps its
// entry's session id current (rvreg.UpdateSessionID). So when the entry names
// its session, that session is the root, and a list with no row for it is
// another daemon that re-bound the port; no second snapshot is needed to tell
// them apart.
//
// An entry that names no session yet has only the answer to go on, so the
// root's session comes from a separate read, and the caller's requirement that
// the list carry a row for it rejects a daemon swap between the two calls.
func probeRootSessionID(ctx context.Context, client *appwire.Client, entry rendezvous.Entry) (string, bool) {
	if named := strings.TrimSpace(entry.SessionID); named != "" {
		return named, true
	}
	response, err := client.ThreadRead(ctx, appwire.ThreadReadParams{})
	if err != nil {
		return "", false
	}
	root := response.Thread
	if strings.TrimSpace(root.ID) == "" {
		return "", false
	}
	rootID := statusThreadID(root)
	return rootID, rootID != ""
}

// probeDaemonLifecycle reads the daemon's retirement lifecycle through the
// typed daemon/status contract. Any error means the capability is unknown
// (nil, false) — never guessed from thread state.
func probeDaemonLifecycle(ctx context.Context, client *appwire.Client) (*appwire.DaemonLifecycle, bool) {
	resp, err := client.DaemonStatus(ctx, appwire.DaemonStatusParams{})
	if err != nil {
		return nil, false
	}
	lifecycle := resp.Lifecycle
	return &lifecycle, true
}

func statusThreadID(thread appwire.Thread) string {
	if sessionID := strings.TrimSpace(thread.SessionID); sessionID != "" {
		return sessionID
	}
	return strings.TrimSpace(thread.ID)
}

// subagentStatesFromDelegates maps each retained delegate's child session to
// the status its durable lifecycle implies: idle, active (awaiting when the
// delegate needs attention), or "" for a lifecycle the navigation has no
// status for. Closed delegates are absent. A stable delegate's child thread can
// retain an older active projection while the runtime is kept for a later
// resume, so the delegate lifecycle is authoritative for an idle child. It
// returns nil when there are no diagnostics.
func subagentStatesFromDelegates(diagnostics *appwire.EvenerDiagnostics) map[string]string {
	if diagnostics == nil {
		return nil
	}
	states := make(map[string]string)
	for _, delegate := range diagnostics.Delegates {
		childID := strings.TrimSpace(delegate.ChildSessionID)
		lifecycle := strings.TrimSpace(delegate.Lifecycle)
		if childID == "" || lifecycle == "closed" {
			continue
		}
		state := ""
		switch lifecycle {
		case "idle":
			state = appwire.ThreadStatusIdle
		case "running":
			state = appwire.ThreadStatusActive
			if delegate.NeedsAttention {
				state = appwire.ThreadStatusAwaiting
			}
		}
		states[childID] = state
	}
	return states
}

func splitNonAgentJobs(diagnostics *appwire.EvenerDiagnostics) ([]appwire.EvenerJobInfo, []appwire.EvenerJobInfo) {
	if diagnostics == nil {
		return nil, nil
	}
	return SplitNonAgentJobs(diagnostics.Jobs)
}

// diagnosticsWatches returns a daemon's own live-watch rows. A nil diagnostics
// (old daemon, or a probe that listed nothing) and a diagnostics that omits
// Watches both yield an empty list: absence is never an error. It mirrors
// diagnosticsJobs — the input is already the daemon's bounded watch inventory,
// so no hub-side cap is introduced here.
func diagnosticsWatches(diagnostics *appwire.EvenerDiagnostics) []appwire.EvenerWatchInfo {
	if diagnostics == nil {
		return nil
	}
	return diagnostics.Watches
}

// SplitNonAgentJobs separates non-delegate jobs into active and terminal
// groups for navigation consumers. The input is already the daemon's bounded
// diagnostic inventory, so the function preserves its order within each group.
func SplitNonAgentJobs(jobs []appwire.EvenerJobInfo) ([]appwire.EvenerJobInfo, []appwire.EvenerJobInfo) {
	var running, completed []appwire.EvenerJobInfo
	for _, job := range jobs {
		if isDelegateJob(job.JobType) {
			continue
		}
		if terminalJobStatus(job.Status) {
			completed = append(completed, job)
		} else {
			running = append(running, job)
		}
	}
	return running, completed
}

// isDelegateJob reports whether a job's type is a delegate run: an agent's
// job, whose session has its own row, rather than work the owning session
// waits on.
func isDelegateJob(jobType string) bool {
	return strings.TrimSpace(jobType) == "delegate"
}

func terminalJobStatus(status string) bool {
	return appwire.JobStatus(strings.TrimSpace(status)).IsTerminal()
}
