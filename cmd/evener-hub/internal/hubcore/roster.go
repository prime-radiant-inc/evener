package hubcore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/spf13/afero"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/execsupport/componentlog"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/rendezvous"
)

// LiveEntry is the hub's view of a single live daemon, combining
// rendezvous-file metadata with dynamic state resolved via AppWire.
type LiveEntry struct {
	rendezvous.Entry
	SessionID  string
	probedName string
	// RosterInstanceID preserves a remote session's identity when SessionID
	// is its stable, source-qualified tree key. Local entries use SessionID.
	RosterInstanceID string
	Status           string // most-recent daemon state ("active", "idle", "awaiting", etc.)
	// ActiveTurnID and ActiveTurnStartedAt are volatile facts from the latest
	// successful local probe. A retained record clears both rather than claiming
	// that a previously observed turn is still running.
	ActiveTurnID        string
	ActiveTurnStartedAt int64
	ProbeState          appwire.ThreadProbeState
	Crashed             bool // true only for a retained record whose daemon PID is confirmed gone
	HostOffline         bool // true for the last-known row of a host that this hub does not reach
	PendingAsk          bool // true while the daemon reports an unanswered ask_user question
	AwaitingAnswer      bool // true while the daemon reports send_and_await_answer still awaiting the human's reply
	PendingEscalation   bool // true while a native sandbox escalation or ACP permission awaits a decision
	// Manager is the session's own start-time Manager property, as its daemon
	// projects it. It is fixed for the session's life, so one probe answer
	// stays current for the entry's lifetime.
	Manager bool
	// PendingEscalations holds only native sandbox cards, oldest first. An ACP
	// permission sets PendingEscalation without adding a sandbox card.
	// A card carries the full literal denied path for informed consent, so it
	// reaches human clients only, as thread/read's cards already do.
	PendingEscalations []appwire.SandboxEscalationRequested
	// PendingQuestion is the first question of the daemon's pending ask
	// (S1b), from the same root row as PendingAsk; nil while none waits and
	// from a daemon that predates it. A row names it only while PendingAsk is
	// set, and rosterFingerprint hashes it: a question answered and another
	// asked between two probes leaves PendingAsk and Status where they were.
	PendingQuestion *appwire.PendingQuestion
	PendingAskState *appwire.PendingAskState
	// Failure summarizes the failed turn the session rests on (S1c), from the
	// same root row as Status; the daemon sends it only while that status is
	// systemError, or while a working session's model call waits out a usage
	// limit (its ResumesAt is set). rosterFingerprint hashes it: a turn
	// retried and failed again between two probes leaves Status where it was.
	Failure *appwire.ThreadFailure
	// Capabilities mirrors the daemon's own Evener capability set from the
	// probe that produced this entry, so list projections can advertise the
	// daemon's answer instead of a hand approximation (#1840's one-answer
	// rule: the same session must not read differently from ListThreads and
	// from ThreadRead). CapabilitiesKnown false means no probe read one and
	// the approximation takes over; the zero value alone is not that signal,
	// because a daemon can legitimately answer an all-false set.
	Capabilities       appwire.ThreadCapabilities
	CapabilitiesKnown  bool
	RunningSubagentIDs []string // in-process children reported by this daemon; not independently routable
	// subagentsListed is true when RunningSubagentIDs came from the daemon's
	// thread list, which names exactly the children it serves. A freshly spawned
	// daemon's own read also names resting children that it has yet to load.
	subagentsListed bool
	// RunningSubagentStates carries each listed child's projected status
	// ("active", "idle", ...) when the daemon reports it. Retained stable
	// delegates with no current run are projected as idle even if their child
	// thread has a stale active status. A listed child with no entry has an
	// unknown state (old daemon) — callers must NOT treat liveness as activity,
	// and fold a no-state child to idle rather than active. Keyed by child
	// session ID; a defensive copy rides every List/Find like the IDs slice.
	RunningSubagentStates map[string]string
	// RunningJobs contains non-terminal, non-agent work reported by the daemon,
	// such as shell and watch jobs. Delegate jobs stay represented by the
	// descendant fields above so consumers do not render duplicate agent rows.
	RunningJobs []appwire.EvenerJobInfo
	// CompletedJobs contains recent terminal non-agent jobs. Delegate jobs stay
	// represented by descendant sessions for the same reason as RunningJobs.
	CompletedJobs []appwire.EvenerJobInfo
	// Watches contains the live watches this daemon reports. The rows are this
	// session's own; a receiver watch that two sessions can see is carried by
	// each session's own diagnostics and is never aggregated across sessions,
	// so a tree rollup cannot count one watch twice. An older daemon omits the
	// source field entirely, which lands here as an empty list.
	Watches []appwire.EvenerWatchInfo
	// ChildWatches carries each listed in-process child's own live watches,
	// keyed by child session ID. A child has no LiveEntry of its own (children
	// are not independently routable), so without this a child row read its
	// watches from a zero LiveEntry and showed none. The rows are the child's
	// own, never merged across sessions, matching Watches' rollup rule. An older
	// daemon that carries no per-child watches omits the entry entirely.
	ChildWatches map[string][]appwire.EvenerWatchInfo
	// ChildQuotaWaits carries each listed in-process child whose model call
	// is waiting out a provider usage limit: the limit's summary, with the
	// time the call resumes, keyed by child session ID. A child has no
	// LiveEntry of its own, so this is how the child's thread-list row (the
	// hub's read-only alias) says it waits (S09). A child not waiting is
	// absent.
	ChildQuotaWaits map[string]*appwire.ThreadFailure
	Project         identifier.Project // canonical identity resolved at hub ingestion, when available
	// Lifecycle is the daemon's retirement lifecycle as of the probe that
	// produced this entry; nil when the daemon could not answer
	// evener/daemon/status (capability unknown). A failed lifecycle probe
	// clears capability, never process ownership.
	Lifecycle *appwire.DaemonLifecycle
	// LifecycleFresh reports whether Lifecycle (or its absence) came from a
	// daemon/status answer in that same probe.
	LifecycleFresh bool
	// Tasks is the session's task-list progress as of the probe that produced
	// this entry, which the row's task line shows. nil means the daemon cannot
	// read its task state; a present zero is an authoritative empty list.
	Tasks *appwire.TaskAggregate
	// AgentNote is the session's whiteboard. Other sessions read it when they
	// list their peers; no navigation row shows it.
	AgentNote string
	// Activity is the daemon's pulse meter sample for the root's whole tree,
	// from the probe that produced this entry (S5). evener/activity/read serves
	// it and navigation never does. rosterFingerprint leaves it out on purpose:
	// its bars move every minute a session works, and hashing them would bump
	// navigation revisions and broadcast an invalidation on every probe.
	Activity *appwire.ThreadActivity
	// Subagents is the root's whole-tree subagent tally from its probe (S3). It
	// renders on the row's last line and Subagents chip, so rosterFingerprint
	// hashes it; the counts move only when a subagent's run starts or ends.
	Subagents appwire.SubagentTally
	// LastTurnEndedAt is when the session's last turn ended, stamped by its
	// daemon at the turn boundary (S4). It decides Finished versus Idle against
	// the hub's seen marker, so rosterFingerprint hashes it: a turn that starts
	// and ends between two probes leaves Status unchanged and moves only this.
	LastTurnEndedAt time.Time
	// Profile is the provider instance the session's current model runs on,
	// from its probe; the embedded Entry's Provider is the one it started on,
	// and a model switch leaves that behind. A sign-in notice counts the
	// sessions it blocks by it (S11). No row shows it, so rosterFingerprint
	// leaves it out.
	Profile string
	// LastMessage is the opening of the session's last agent message, from its
	// probe (S1d): a Finished row's why line. rosterFingerprint hashes it: a
	// message can land while the status and the turn end hold still.
	LastMessage string
	// CurrentModel is the model the session runs now, from its probe (S17);
	// the embedded Entry's Model is the one it started on, and a model switch
	// leaves that behind. A row names it, so rosterFingerprint hashes it: a
	// switch moves nothing else a row shows.
	CurrentModel string
	// CurrentWorkingDir is where the session works now, from its probe; the
	// embedded Entry's WorkingDir is where it started, and a worktree move
	// leaves that behind. Only a peer listing reads it.
	CurrentWorkingDir string
}

// ProbeResult is the dynamic session state returned by a daemon liveness probe.
type ProbeResult struct {
	SessionID           string
	Name                string
	Status              string
	ActiveTurnID        string
	ActiveTurnStartedAt int64
	PendingAsk          bool
	AwaitingAnswer      bool
	PendingEscalation   bool
	// Manager mirrors LiveEntry.Manager: the session's own start-time Manager
	// property, as its daemon projects it on the root row.
	Manager bool
	// PendingEscalations mirrors LiveEntry.PendingEscalations: the blocked
	// cards from the same root row, in raise order.
	PendingEscalations []appwire.SandboxEscalationRequested
	// PendingQuestion mirrors LiveEntry.PendingQuestion: the first pending
	// question from the same root row as PendingAsk (S1b).
	PendingQuestion *appwire.PendingQuestion
	PendingAskState *appwire.PendingAskState
	// Failure mirrors LiveEntry.Failure: the failure summary from the same
	// root row as Status (S1c).
	Failure *appwire.ThreadFailure
	// Capabilities is the daemon's own Evener capability set from the same
	// projection cut as Status. CapabilitiesKnown reports whether this probe
	// read one: a failed, protocol-mismatched, or legacy probe leaves the set
	// absent, and consumers fall back to their approximation — never to an
	// empty set they would mistake for the daemon's answer.
	Capabilities       appwire.ThreadCapabilities
	CapabilitiesKnown  bool
	RunningSubagentIDs []string
	// SubagentsListed mirrors LiveEntry.subagentsListed.
	SubagentsListed       bool
	RunningSubagentStates map[string]string
	RunningJobs           []appwire.EvenerJobInfo
	CompletedJobs         []appwire.EvenerJobInfo
	// Lifecycle mirrors LiveEntry.Lifecycle: the retirement lifecycle from
	// this probe, nil when the daemon could not answer daemon/status.
	Lifecycle *appwire.DaemonLifecycle
	// LifecycleFresh reports whether daemon/status answered in this probe.
	LifecycleFresh bool
	Watches        []appwire.EvenerWatchInfo
	ChildWatches   map[string][]appwire.EvenerWatchInfo
	// ChildQuotaWaits mirrors LiveEntry.ChildQuotaWaits.
	ChildQuotaWaits map[string]*appwire.ThreadFailure
	// Tasks mirrors LiveEntry.Tasks: the root's task-list progress from the
	// same projection cut as Status.
	Tasks *appwire.TaskAggregate
	// AgentNote mirrors LiveEntry.AgentNote.
	AgentNote string
	// Activity is the root tree's pulse meter sample (S5), nil from a daemon
	// that predates it. See LiveEntry.Activity.
	Activity *appwire.ThreadActivity
	// Subagents is the listed root's whole-tree subagent tally (S3); zero from
	// a daemon that predates it and for a tree with no subagent.
	Subagents appwire.SubagentTally
	// LastTurnEndedAt is when the listed root's last turn ended (S4); zero from
	// a daemon that predates it, or before any turn has ended.
	LastTurnEndedAt time.Time
	// Profile mirrors LiveEntry.Profile: the provider instance of the root's
	// current model.
	Profile string
	// LastMessage mirrors LiveEntry.LastMessage: the opening of the listed
	// root's last agent message (S1d), empty from a daemon that predates it.
	LastMessage string
	// CurrentModel mirrors LiveEntry.CurrentModel: the listed root's model as
	// its daemon reports it now (S17).
	CurrentModel string
	// CurrentWorkingDir mirrors LiveEntry.CurrentWorkingDir.
	CurrentWorkingDir string
	// ProtocolMismatch: the endpoint answered, but as a daemon this hub cannot
	// talk to (restart required). Such an answer names no session of its own,
	// so it does not vouch for the entry's PID the way a bound answer does.
	ProtocolMismatch bool
	OK               bool
}

// Prober is implemented by liveness-checking strategies.
//
// A Prober verifies a daemon is reachable AND returns its current
// session_id (which may have changed under thread/clear since the
// rendezvous file was written) and the daemon's current state.
type Prober interface {
	Probe(entry rendezvous.Entry) ProbeResult
}

// cloneSubagentStates defensive-copies a running-subagent state map; nil
// stays nil so "daemon carried no states" survives every hand-off intact.
func cloneSubagentStates(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	maps.Copy(out, in)
	return out
}

func cloneRunningJobs(in []appwire.EvenerJobInfo) []appwire.EvenerJobInfo {
	return appwire.CloneEvenerJobs(in)
}

func cloneWatches(in []appwire.EvenerWatchInfo) []appwire.EvenerWatchInfo {
	return appwire.CloneEvenerWatches(in)
}

func cloneChildWatches(in map[string][]appwire.EvenerWatchInfo) map[string][]appwire.EvenerWatchInfo {
	if in == nil {
		return nil
	}
	out := make(map[string][]appwire.EvenerWatchInfo, len(in))
	for childID, watches := range in {
		out[childID] = appwire.CloneEvenerWatches(watches)
	}
	return out
}

func cloneChildQuotaWaits(in map[string]*appwire.ThreadFailure) map[string]*appwire.ThreadFailure {
	if in == nil {
		return nil
	}
	out := make(map[string]*appwire.ThreadFailure, len(in))
	for childID, failure := range in {
		out[childID] = appwire.CloneThreadFailure(failure)
	}
	return out
}

// ProbedName is the session's current name as its daemon last reported it.
func (e LiveEntry) ProbedName() string {
	return e.probedName
}

// CloneLiveEntry returns a copy of in that shares no slice, map or pointer
// with it, so a roster hand-off never aliases the roster's own snapshot.
func CloneLiveEntry(in LiveEntry) LiveEntry {
	out := in
	out.PendingEscalations = append([]appwire.SandboxEscalationRequested(nil), in.PendingEscalations...)
	out.PendingQuestion = appwire.ClonePendingQuestion(in.PendingQuestion)
	out.PendingAskState = appwire.ClonePendingAsk(in.PendingAskState)
	out.Failure = appwire.CloneThreadFailure(in.Failure)
	out.RunningSubagentIDs = append([]string(nil), in.RunningSubagentIDs...)
	out.RunningSubagentStates = cloneSubagentStates(in.RunningSubagentStates)
	out.RunningJobs = cloneRunningJobs(in.RunningJobs)
	out.CompletedJobs = cloneRunningJobs(in.CompletedJobs)
	out.Lifecycle = cloneDaemonLifecycle(in.Lifecycle)
	out.Watches = cloneWatches(in.Watches)
	out.ChildWatches = cloneChildWatches(in.ChildWatches)
	out.ChildQuotaWaits = cloneChildQuotaWaits(in.ChildQuotaWaits)
	out.Tasks = appwire.CloneTaskAggregate(in.Tasks)
	out.Activity = appwire.CloneThreadActivity(in.Activity)
	return out
}

// cloneDaemonLifecycle deep-copies a lifecycle snapshot (including its blocker
// lists and last attempt) so a roster hand-off can never alias the probe's
// copy; nil stays nil so "capability unknown" survives intact.
func cloneDaemonLifecycle(in *appwire.DaemonLifecycle) *appwire.DaemonLifecycle {
	if in == nil {
		return nil
	}
	out := *in
	out.Blockers = append([]appwire.DaemonBlocker(nil), in.Blockers...)
	if in.LastAttempt != nil {
		attempt := *in.LastAttempt
		// slices.Clone keeps an empty list non-nil, so an error-only attempt
		// still encodes "blockers": [].
		attempt.Blockers = slices.Clone(in.LastAttempt.Blockers)
		out.LastAttempt = &attempt
	}
	return &out
}

// crashedFileRetention is how long Refresh keeps a dead PID's rendezvous file
// on disk (and its "errored" entry in the roster, kata zm6s) after the
// daemon's StartedAt. Past that, the crash is old news and the file is
// garbage-collected so dead-pid files don't accumulate forever.
const crashedFileRetention = 24 * time.Hour

type rosterWatcher interface {
	Add(string) error
	Close() error
	Events() <-chan fsnotify.Event
	Errors() <-chan error
}

type fsnotifyWatcher struct{ *fsnotify.Watcher }

func (w fsnotifyWatcher) Events() <-chan fsnotify.Event { return w.Watcher.Events }
func (w fsnotifyWatcher) Errors() <-chan error          { return w.Watcher.Errors }

type rosterTicker interface {
	C() <-chan time.Time
	Stop()
}

type timeTicker struct{ *time.Ticker }

func (t timeTicker) C() <-chan time.Time { return t.Ticker.C }

// Roster maintains the live-daemon set on the host. Reads of the underlying
// rendezvous directory are decoupled from network probes via the Prober
// interface so unit tests can substitute a stub.
type Roster struct {
	runDir string
	prober Prober

	// fs is the filesystem the roster creates runDir through. It defaults to
	// afero.NewOsFs() (whose calls forward straight to the os package, so
	// behavior is identical to a direct os.MkdirAll); tests and fuzzers inject
	// an in-memory or sandboxed filesystem via SetFs.
	fs afero.Fs

	mu           sync.RWMutex
	bySess       map[string]LiveEntry // session_id -> entry
	byPID        map[int]LiveEntry    // pid -> entry (for fsnotify event correlation)
	unconfirmed  []rendezvous.Entry   // live PIDs whose daemon ownership has not been established
	ownershipErr error
	// A completed pass may publish unless a newer pass already published.
	refreshGen        uint64
	publishedGen      uint64
	scanPublishedGen  uint64
	entryPublishedGen map[int]uint64
	// publication numbers the listings publishListingLocked has installed.
	// listing is the current publication's listing: readers inside one
	// publication derive from this one slice instead of rebuilding the per-PID
	// projection per call. Both are replaced whole under mu, listing after the
	// maps and fingerprint, so a reader that takes them together can never
	// label old entries with a new publication or see a half-built list.
	publication             uint64
	listing                 []LiveEntry
	unconfirmedDisk         map[int]rendezvous.Entry
	ownershipRefreshRunning bool
	queuedOwnershipRefresh  *rosterRefreshBatch

	// procIdentity is what the host says about the process a rendezvous
	// entry names: gone or verifiably another process (NotOwner, the crashed
	// path), the daemon itself, or nothing it can vouch for. Consulted only
	// when the probe did not answer for the entry's own session.
	procIdentity func(rendezvous.Entry) ProcessIdentity

	// watchReadyFn is called by Watch immediately after the fsnotify watcher has
	// been registered on runDir. Nil in production; injected by tests to
	// synchronize file-creation events without wall-clock sleeps.
	watchReadyFn func()
	newWatcher   func() (rosterWatcher, error)
	newTicker    func(time.Duration) rosterTicker

	// onChange, when set via SetOnChange, is fired by Refresh only when the
	// live set's membership, per-session status, running-child set, or unresolved ownership changes.
	onChange func()
	// fingerprint is the live-set hash from the most recent Refresh (see
	// rosterFingerprint), used to gate onChange against no-op refreshes.
	fingerprint uint64

	// A whole turn can run between idle probes, and a name can arrive
	// after it ends. Both need a targeted past-index refresh before
	// navigation publishes.
	onStatusChange func(sessionIDs ...string)
	// onSessionGone, when set via SetOnSessionGone, is fired by Refresh for a
	// session that left the listing for good: its daemon's process is gone
	// (the crashed path) or its rendezvous file is (a clean exit). Never for
	// a claim parked unresolved - that daemon may still be there.
	onSessionGone func(gone LiveEntry)
	// onFenceEnded, when set via SetOnFenceEnded, is fired by Refresh for a
	// session that a daemon of another protocol holds no longer.
	onFenceEnded func(was LiveEntry)
	// onSubagentsServed, when set via SetOnSubagentsServed, is fired by Refresh
	// for children that a daemon has begun to serve.
	onSubagentsServed func(childIDs []string)
}

// NewRoster returns a Roster that scans runDir on demand.
//
// If prober is nil, liveness is assumed (used for tests).
func NewRoster(runDir string, prober Prober) *Roster {
	r := &Roster{
		runDir:            runDir,
		prober:            prober,
		fs:                afero.NewOsFs(),
		bySess:            make(map[string]LiveEntry),
		byPID:             make(map[int]LiveEntry),
		entryPublishedGen: make(map[int]uint64),
		unconfirmedDisk:   make(map[int]rendezvous.Entry),
		procIdentity:      processIdentity,
		newWatcher: func() (rosterWatcher, error) {
			w, err := fsnotify.NewWatcher()
			return fsnotifyWatcher{w}, err
		},
		newTicker: func(d time.Duration) rosterTicker { return timeTicker{time.NewTicker(d)} },
	}
	r.listing = r.listLocked()
	return r
}

// SetFs overrides the roster's filesystem. Production defaults to
// afero.NewOsFs() (identical to direct os calls); tests and fuzzers inject an
// in-memory or sandboxed filesystem. Returns the roster for call chaining.
func (r *Roster) SetFs(fs afero.Fs) *Roster {
	r.fs = fs
	return r
}

// SetProcessAlive overrides process liveness alone: a PID the probe calls dead
// is NotOwner, one it calls alive is Unknown. Tests with synthetic rendezvous
// claims must not depend on whether their PIDs exist on the host.
func (r *Roster) SetProcessAlive(alive func(pid int) bool) *Roster {
	return r.SetProcessIdentity(func(entry rendezvous.Entry) ProcessIdentity {
		if !alive(entry.PID) {
			return ProcessNotOwner
		}
		return ProcessIdentityUnknown
	})
}

// ProcessIdentity is what the host can say about the process behind a
// rendezvous entry whose daemon stopped answering.
//
// Why the roster asks. A daemon that crashed leaves its rendezvous file, and
// the kernel may hand its PID to anything. To liveness (signal 0) that reuse
// looks exactly like a busy daemon missing one probe, so a confirmed entry
// would stay listed for as long as the unrelated process lived, its relay
// would keep dialling a dead endpoint, and the session's subscribers would
// never be told the daemon is gone. The probe tells the two apart through the
// same verifier force-stop binds to (daemonprocess.Identify): only positive
// evidence - the process is gone, or its owner or earliest possible start
// cannot be the daemon's - counts against the entry; a busy daemon that is
// still itself, an entry without the fields verification needs, and a host
// that cannot inspect all keep the route exactly as liveness alone would.
type ProcessIdentity int

const (
	// ProcessIdentityUnknown: the host cannot verify ownership (platform
	// without generation-bound process inspection, or an entry from a daemon
	// that recorded no state directory or start time). Liveness alone decides,
	// as it always has.
	ProcessIdentityUnknown ProcessIdentity = iota
	// ProcessOwnsEntry: the live process is the daemon that wrote the entry.
	ProcessOwnsEntry
	// ProcessNotOwner: the PID is alive but belongs to something else, or the
	// daemon has exited.
	ProcessNotOwner
)

// SetProcessIdentity overrides the process-identity probe, for the same reason
// SetProcessAlive exists.
func (r *Roster) SetProcessIdentity(probe func(rendezvous.Entry) ProcessIdentity) *Roster {
	r.procIdentity = probe
	return r
}

// NewRosterWithEntries returns a Roster pre-seeded with the given live entries,
// bypassing the rendezvous-dir scan. Each entry is indexed by its PID (for List)
// and, when non-empty, by its SessionID (for Find), mirroring how Refresh
// populates the roster. It exists so callers in other packages can stand up a
// roster with synthetic live entries (the rendezvous dir and prober are empty).
func NewRosterWithEntries(entries ...LiveEntry) *Roster {
	r := NewRoster("", nil)
	for _, e := range entries {
		e = CloneLiveEntry(e)
		r.byPID[e.PID] = e
		if e.SessionID != "" {
			r.bySess[e.SessionID] = e
		}
	}
	r.listing = r.listLocked()
	return r
}

// SetOnChange registers a callback fired by Refresh only when the live set's
// membership or observable per-session state actually changes. Nil disables
// the hook.
func (r *Roster) SetOnChange(fn func()) {
	r.mu.Lock()
	r.onChange = fn
	r.mu.Unlock()
}

// SetOnStatusChange reports the sorted IDs whose status or name changed or
// whose LastTurnEndedAt advanced. Refresh reports all changes together before
// the gone and listing-change hooks. Nil disables the hook.
func (r *Roster) SetOnStatusChange(fn func(sessionIDs ...string)) {
	r.mu.Lock()
	r.onStatusChange = fn
	r.mu.Unlock()
}

// SetOnSessionGone registers a callback fired by Refresh, once, for each
// session whose daemon has left for good. The relay uses it to tell that
// session's subscribers to re-read: the daemon's own close frame is not
// guaranteed to reach them (it may be revoked with the connection), and
// nothing else would. The entry is the daemon's last listing, with Crashed set
// when its process died without the shutdown that removes its file.
func (r *Roster) SetOnSessionGone(fn func(gone LiveEntry)) {
	r.mu.Lock()
	r.onSessionGone = fn
	r.mu.Unlock()
}

// SetOnFenceEnded registers a callback fired by Refresh, once, for each session
// whose daemon spoke another protocol and holds it no longer: it left for good,
// or a daemon of this version serves the session now. It runs after the gone
// hook. No relay feeds the subscribers of such a session, so nothing else tells
// them that it takes messages again.
func (r *Roster) SetOnFenceEnded(fn func(was LiveEntry)) {
	r.mu.Lock()
	r.onFenceEnded = fn
	r.mu.Unlock()
}

// SetOnSubagentsServed registers a callback fired by Refresh, once per daemon,
// for each child that the daemon lists for the first time. Until then a read of
// the child is answered from saved history, and nothing feeds its subscribers:
// a daemon loads a resting child only when there is work for it, which can be
// long after the session itself was resumed.
func (r *Roster) SetOnSubagentsServed(fn func(childIDs []string)) {
	r.mu.Lock()
	r.onSubagentsServed = fn
	r.mu.Unlock()
}

// ServesSubagent reports whether the daemon of sessionID has listed childID.
func (r *Roster) ServesSubagent(sessionID, childID string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Contains(r.bySess[sessionID].servedSubagents(), childID)
}

// SubagentServer returns the PID of the live daemon that has listed childID, or
// 0. A fresh daemon also names resting children that it has yet to load
// (SubagentOwner); nothing feeds the readers of those.
func (r *Roster) SubagentServer(childID string) int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, entry := range r.bySess {
		if slices.Contains(entry.servedSubagents(), childID) {
			return entry.PID
		}
	}
	return 0
}

// servedSubagents names the children that the entry's daemon has listed.
func (e LiveEntry) servedSubagents() []string {
	if e.Crashed || !e.subagentsListed {
		return nil
	}
	return e.RunningSubagentIDs
}

// fenced reports whether the entry's daemon speaks another protocol, or did
// until it died. A claim parked unresolved carries no status, only the protocol
// its file names.
func (e LiveEntry) fenced() bool {
	return e.Status == appwire.ThreadStatusRestartRequired || e.Protocol != "" && e.Protocol != appwire.ProtocolVersion
}

// Refresh re-scans the rendezvous dir and updates the in-memory roster.
//
// Probes run concurrently and WITHOUT the roster lock held, so List() never
// blocks on network I/O and always returns the last good snapshot; the new
// snapshot is swapped in atomically at the end. A daemon that fails its
// liveness probe is kept as long as its process is still alive — a transient
// probe miss (busy daemon, overloaded host) must not blank the session from the
// UI. It is dropped only when its process is gone (a stale rendezvous file).
func (r *Roster) Refresh() {
	_ = r.refresh()
}

func (r *Roster) refresh() error {
	r.mu.Lock()
	r.refreshGen++
	generation := r.refreshGen
	r.mu.Unlock()

	var entries []rendezvous.Entry
	// An unconfigured roster has no discovery directory. A configured path
	// disappearing is an incomplete read and must preserve existing ownership.
	if r.runDir != "" {
		var err error
		entries, err = rendezvous.ListStrict(r.runDir)
		if err != nil {
			r.recordOwnershipError(generation, err)
			return err
		}
	}

	// Snapshot the previous PID map for the keep-alive fallback. Reading
	// it under a brief lock (rather than holding the lock across the
	// probes) keeps List() responsive while a slow probe pass runs.
	r.mu.RLock()
	prevByPID := r.byPID
	previousUnconfirmed := slices.Clone(r.unconfirmed)
	r.mu.RUnlock()

	type probeResult struct {
		entry rendezvous.Entry
		ProbeResult
	}
	results := make([]probeResult, len(entries))
	var wg sync.WaitGroup
	for i, e := range entries {
		if r.prober == nil {
			results[i] = probeResult{entry: e, OK: true}
			continue
		}
		wg.Add(1)
		go func(i int, e rendezvous.Entry) {
			defer wg.Done()
			results[i] = probeResult{entry: e, ProbeResult: r.prober.Probe(e)}
		}(i, e)
	}
	wg.Wait()

	bySess := make(map[string]LiveEntry, len(entries))
	byPID := make(map[int]LiveEntry, len(entries))
	// confirmedBySess holds only rows a probe confirmed as this hub's live
	// daemon for the session. A protocol-mismatch answer names the session the
	// file carries but vouches for nothing, so it publishes a restart-required
	// row without becoming evidence that a crashed predecessor was superseded.
	confirmedBySess := make(map[string]LiveEntry, len(entries))
	type crashedEntry struct {
		sessionID string
		entry     rendezvous.Entry
	}
	var crashed []crashedEntry
	var unconfirmed []rendezvous.Entry
	unconfirmedDisk := make(map[int]rendezvous.Entry)
	reclaimed := make(map[string]bool)
	// unlink lists the files of dead daemons this refresh has finished with. A
	// scan that began later may publish first, and it learns of the same deaths
	// from the same files, so they go only once this one is published.
	var unlink []rendezvous.Entry
	retainUnconfirmed := func(entry rendezvous.Entry) {
		if !slices.Contains(unconfirmed, entry) {
			unconfirmed = append(unconfirmed, entry)
		}
	}
	for _, res := range results {
		e := res.entry
		// An answering probe is bound to the entry's session (StatusProber)
		// and vouches for it; a protocol-mismatch answer names no session and
		// vouches for nothing. Otherwise the process behind the PID is asked
		// once per entry per refresh (see ProcessIdentity for why): gone or
		// verifiably another process takes the crashed path, never the
		// unconfirmed one. A roster without a prober asks nothing.
		identity := ProcessIdentityUnknown
		if r.prober != nil && (!res.OK || res.ProtocolMismatch) {
			identity = r.procIdentity(e)
		}
		if identity == ProcessNotOwner {
			res.OK = false
		}
		if !res.OK {
			prev, had := prevByPID[e.PID]
			miss := classifyMissedProbe(prev, had, e, identity, previousUnconfirmed)
			for _, claim := range miss.retain {
				retainUnconfirmed(claim)
			}
			switch miss.kind {
			case missRetained:
				unconfirmedDisk[e.PID] = e
			case missReused:
				byPID[e.PID] = miss.entry
				if miss.entry.SessionID != "" {
					if current, ok := bySess[miss.entry.SessionID]; !ok || preferLiveEntry(miss.entry, current) {
						bySess[miss.entry.SessionID] = miss.entry
					}
				}
			case missReclaim:
				unlink = append(unlink, e)
				reclaimed[miss.sessionID] = true
			case missCrashed:
				byPID[e.PID] = miss.entry
				crashed = append(crashed, crashedEntry{sessionID: miss.sessionID, entry: e})
				if current, ok := bySess[miss.sessionID]; !ok || preferLiveEntry(miss.entry, current) {
					bySess[miss.sessionID] = miss.entry
				}
			}
			continue
		}
		live := liveEntryFromProbe(e, res.ProbeResult)
		if res.SessionID != "" {
			if prev, ok := bySess[res.SessionID]; !ok || preferLiveEntry(live, prev) {
				bySess[res.SessionID] = live
			}
			if !res.ProtocolMismatch {
				if prev, ok := confirmedBySess[res.SessionID]; !ok || preferLiveEntry(live, prev) {
					confirmedBySess[res.SessionID] = live
				}
			}
		}
		byPID[e.PID] = live
	}

	// A live daemon supersedes its session's crashed predecessor. Reclaim the
	// predecessor's file so retiring the replacement cleanly cannot
	// resurface the old crash as an error. The exact-ownership guard leaves a
	// replacement that reused the PID intact, and only a session-confirming
	// probe counts as the replacement: neither a retained keep-alive row nor a
	// protocol-mismatch answer is evidence that the crash record was superseded.
	for _, c := range crashed {
		live, ok := confirmedBySess[c.sessionID]
		if !ok {
			continue
		}
		if !daemonprocess.Supersedes(c.sessionID, live.PID, live.StateDir, c.entry) {
			continue
		}
		delete(byPID, c.entry.PID)
		unlink = append(unlink, c.entry)
	}

	r.mu.Lock()
	if generation < r.publishedGen {
		r.mu.Unlock()
		return nil
	}
	// A newer single-daemon confirmation supersedes only that daemon's
	// observation. Keep the complete scan's findings for every other PID.
	merged := false
	for pid, confirmed := range r.entryPublishedGen {
		if confirmed > generation {
			if live, ok := r.byPID[pid]; ok {
				byPID[pid] = live
				merged = true
			}
			delete(unconfirmedDisk, pid)
			unconfirmed = slices.DeleteFunc(unconfirmed, func(claim rendezvous.Entry) bool { return claim.PID == pid })
			continue
		}
		delete(r.entryPublishedGen, pid)
		if _, inScan := byPID[pid]; inScan {
			continue
		}
		live, ok := r.byPID[pid]
		if !ok || live.Crashed {
			continue
		}
		if prev, had := prevByPID[pid]; had && sameDaemonIdentity(prev.Entry, live.Entry) {
			continue
		}
		diskClaim, unconfirmedOnDisk := unconfirmedDisk[pid]
		if !unconfirmedOnDisk || !sameDaemonIdentity(diskClaim, live.Entry) {
			continue
		}
		byPID[pid] = retainedProbeEntry(live)
		delete(unconfirmedDisk, pid)
		unconfirmed = slices.DeleteFunc(unconfirmed, func(claim rendezvous.Entry) bool { return claim.PID == pid })
		merged = true
	}
	if merged {
		bySess = make(map[string]LiveEntry, len(byPID))
		for _, live := range byPID {
			if live.SessionID == "" {
				continue
			}
			if previous, ok := bySess[live.SessionID]; !ok || preferLiveEntry(live, previous) {
				bySess[live.SessionID] = live
			}
		}
	}
	r.publishedGen = generation
	r.scanPublishedGen = generation
	r.unconfirmedDisk = unconfirmedDisk
	ownershipCleared := r.ownershipErr != nil
	r.ownershipErr = nil
	publication := r.publishListingLocked(bySess, byPID, unconfirmed, reclaimed)
	publication.changed = publication.changed || ownershipCleared
	r.mu.Unlock()
	publication.fire()
	for _, dead := range unlink {
		// A daemon confirmed since the scan keeps its file.
		if _, listed := byPID[dead.PID]; !listed {
			_ = rendezvous.RemoveIfOwned(r.runDir, dead)
		}
	}
	return nil
}

// listingPublication is one swap of the listing and what it owes the hooks:
// which sessions changed status, which left, and whether anything observable
// moved at all.
type listingPublication struct {
	changed        bool
	statusChanges  []string
	gone           []LiveEntry
	fenceEnded     []LiveEntry
	served         []string
	onStatusChange func(sessionIDs ...string)
	onSessionGone  func(gone LiveEntry)
	onFenceEnded   func(was LiveEntry)
	onServed       func(childIDs []string)
	onChange       func()
}

// publishListingLocked replaces the published state and installs its listing,
// accounting for it against the publication immediately before, under r.mu
// (the caller holds it, and fires the result after unlocking). It is the one
// place a session can leave the listing, however the publication came about -
// a full refresh or a single spawned daemon's confirmation - so a departure is
// announced from here and nowhere else, and measured against the state
// actually being replaced: two publications that overlapped each snapshot the
// same earlier state, and would otherwise both announce one session gone.
//
// reclaimed names the sessions whose dead daemon's file the refresh unlinked
// instead of listing it.
func (r *Roster) publishListingLocked(bySess map[string]LiveEntry, byPID map[int]LiveEntry, unconfirmed []rendezvous.Entry, reclaimed map[string]bool) listingPublication {
	prevBySess, prevUnconfirmed := r.bySess, r.unconfirmed
	fp := rosterFingerprint(bySess)
	publication := listingPublication{
		changed:        fp != r.fingerprint || !slices.Equal(prevUnconfirmed, unconfirmed),
		gone:           sessionsGone(prevBySess, prevUnconfirmed, bySess, unconfirmed, reclaimed),
		onStatusChange: r.onStatusChange,
		onSessionGone:  r.onSessionGone,
		onFenceEnded:   r.onFenceEnded,
		onServed:       r.onSubagentsServed,
		onChange:       r.onChange,
	}
	for _, was := range publication.gone {
		if was.fenced() {
			publication.fenceEnded = append(publication.fenceEnded, was)
		}
	}
	for id, cur := range bySess {
		prev, had := prevBySess[id]
		if had && (prev.Status != cur.Status || prev.probedName != cur.probedName || cur.LastTurnEndedAt.After(prev.LastTurnEndedAt)) {
			publication.statusChanges = append(publication.statusChanges, id)
		}
		if had && !prev.Crashed && prev.fenced() && !cur.Crashed && !cur.fenced() {
			publication.fenceEnded = append(publication.fenceEnded, CloneLiveEntry(prev))
		}
		var before []string
		if prev.PID == cur.PID {
			before = prev.servedSubagents()
		}
		for _, child := range cur.servedSubagents() {
			if !slices.Contains(before, child) {
				publication.served = append(publication.served, child)
			}
		}
	}
	slices.Sort(publication.statusChanges)
	slices.Sort(publication.served)
	r.bySess, r.byPID, r.unconfirmed, r.fingerprint = bySess, byPID, unconfirmed, fp
	r.publication++
	r.listing = r.listLocked()
	return publication
}

// fire runs the hooks a publication owes, outside the lock.
func (p listingPublication) fire() {
	if p.onStatusChange != nil && len(p.statusChanges) != 0 {
		p.onStatusChange(p.statusChanges...)
	}
	if p.onSessionGone != nil {
		for _, entry := range p.gone {
			p.onSessionGone(entry)
		}
	}
	if p.onFenceEnded != nil {
		for _, entry := range p.fenceEnded {
			p.onFenceEnded(entry)
		}
	}
	if p.onServed != nil && len(p.served) != 0 {
		p.onServed(p.served)
	}
	if p.changed && p.onChange != nil {
		p.onChange()
	}
}

// sessionsGone is every session the previous publication still held - listed
// live, or parked as an unresolved claim - that this one holds as neither:
// crashed (its process gone) or absent (its file gone). A session whose claim
// is parked unresolved now is not gone - a probe was missed while its process
// answers - and a session already crashed was announced when it crashed.
func sessionsGone(prev map[string]LiveEntry, prevUnconfirmed []rendezvous.Entry, cur map[string]LiveEntry, unconfirmed []rendezvous.Entry, reclaimed map[string]bool) []LiveEntry {
	named := func(claims []rendezvous.Entry, id string) bool {
		return slices.ContainsFunc(claims, func(claim rendezvous.Entry) bool {
			return claim.SessionID == id || claim.ThreadID == id
		})
	}
	held := map[string]LiveEntry{}
	for id, was := range prev {
		if !was.Crashed {
			held[id] = was
		}
	}
	for _, claim := range prevUnconfirmed {
		id := envvars.FirstNonEmpty(claim.SessionID, claim.ThreadID)
		if _, ok := held[id]; id != "" && !ok {
			held[id] = LiveEntry{Entry: claim, SessionID: id}
		}
	}
	var gone []LiveEntry
	for id, was := range held {
		now, listed := cur[id]
		if listed && !now.Crashed {
			continue
		}
		if named(unconfirmed, id) {
			continue
		}
		left := CloneLiveEntry(was)
		left.Crashed = listed || reclaimed[id]
		gone = append(gone, left)
	}
	slices.SortFunc(gone, func(a, b LiveEntry) int { return cmp.Compare(a.SessionID, b.SessionID) })
	return gone
}

// OwnershipError reports an incomplete full scan. Individual daemon
// confirmations cannot establish that the remaining ownership claims are absent.
func (r *Roster) OwnershipError() error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.ownershipErr
}

// DaemonOwnershipAbsent reports whether the roster excludes every possible
// daemon owner, including unresolved claims. This permits retained sessions
// with deleted ancestry to recover without guessing which daemon owns them.
func (r *Roster) DaemonOwnershipAbsent() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.ownershipErr != nil || len(r.unconfirmed) != 0 {
		return false
	}
	for _, entry := range r.byPID {
		if !entry.Crashed {
			return false
		}
	}
	return true
}

func (r *Roster) recordOwnershipError(generation uint64, err error) {
	r.mu.Lock()
	if generation < r.publishedGen {
		r.mu.Unlock()
		return
	}
	// The scan confirmed none of the rows it retained. Keep their identities and
	// routes, but do not keep presenting the previous probe's volatile facts as
	// current. A single-entry confirmation newer than this failed scan remains
	// fresh: it is independent evidence about that one daemon.
	byPID, bySess := maps.Clone(r.byPID), maps.Clone(r.bySess)
	for pid, entry := range byPID {
		if r.entryPublishedGen[pid] <= generation {
			byPID[pid] = retainedProbeEntry(entry)
		}
	}
	for sessionID, entry := range bySess {
		if r.entryPublishedGen[entry.PID] <= generation {
			bySess[sessionID] = retainedProbeEntry(entry)
		}
	}
	ownershipChanged := r.ownershipErr == nil || r.ownershipErr.Error() != err.Error()
	r.publishedGen = generation
	r.ownershipErr = err
	publication := r.publishListingLocked(bySess, byPID, slices.Clone(r.unconfirmed), nil)
	publication.changed = publication.changed || ownershipChanged
	r.mu.Unlock()
	publication.fire()
}

type rosterRefreshBatch struct {
	done chan struct{}
	err  error
}

// RefreshAndWait waits for a scan that starts after this request. Requests
// arriving during a scan share the next scan, so ongoing traffic cannot move
// an existing caller's completion target. Cancellation releases the caller;
// the shared scan continues for the other callers.
func (r *Roster) RefreshAndWait(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	batch := r.queuedOwnershipRefresh
	if batch == nil {
		batch = &rosterRefreshBatch{done: make(chan struct{})}
		r.queuedOwnershipRefresh = batch
	}
	if !r.ownershipRefreshRunning {
		r.ownershipRefreshRunning = true
		go r.refreshOwnership()
	}
	r.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-batch.done:
		return batch.err
	}
}

type missKind int

const (
	// missRetained: the process may still be the daemon but nothing confirms
	// it, so the entry stays an unconfirmed claim and is not published.
	missRetained missKind = iota
	// missReused: the exact rendezvous identity still matches the last
	// confirmed one, so that row is kept with its lifecycle marked stale.
	missReused
	// missReclaim: the daemon is gone and its file is not worth reporting; the
	// refresh unlinks it.
	missReclaim
	// missCrashed: the daemon is gone and left its file behind; the row is
	// published as errored.
	missCrashed
)

// missOutcome is what one refresh does with an entry whose probe missed.
type missOutcome struct {
	kind missKind
	// retain lists the unconfirmed claims to keep, in order.
	retain []rendezvous.Entry
	// entry is the row to publish for missReused and missCrashed.
	entry LiveEntry
	// sessionID is the session a missCrashed row is indexed under, and the one
	// a missReclaim file named, if it named any.
	sessionID string
}

// classifyMissedProbe decides what a probe that did not confirm entry e means.
// prev is the last confirmed row for e's PID (had reports whether there is
// one), identity is the host's verdict on the process behind the PID, and
// previousUnconfirmed holds the claims the previous refresh kept.
func classifyMissedProbe(prev LiveEntry, had bool, e rendezvous.Entry, identity ProcessIdentity, previousUnconfirmed []rendezvous.Entry) missOutcome {
	var outcome missOutcome
	alive := identity != ProcessNotOwner
	if alive {
		for _, claim := range previousUnconfirmed {
			if claim.PID == e.PID {
				outcome.retain = append(outcome.retain, claim)
			}
		}
	}
	// A transient probe miss preserves a route only while the complete
	// rendezvous identity is unchanged. PID liveness cannot confirm a
	// replacement's ownership of either the old or the new session.
	//
	// Nor can it tell a busy daemon from a PID the kernel reused after
	// the daemon crashed: both miss the probe, both answer signal 0,
	// and the crashed daemon's file is byte-identical. The identity
	// verdict taken above folds into `alive`, so a PID verified not
	// to be the daemon's never reaches this branch: it takes the
	// crashed path below and leaves the listing, which is what lets
	// the relay announce the daemon gone.
	if had && alive {
		if !sameDaemonIdentity(prev.Entry, e) {
			resolved := prev.Entry
			resolved.SessionID = prev.SessionID
			outcome.kind = missRetained
			outcome.retain = append(outcome.retain, prev.Entry, resolved, e)
			return outcome
		}
		// The exact identity still matches, so keep the last-known route
		// and status. The probe itself failed, though, so this reused entry
		// carries no fresh lifecycle observation: clear the capability and
		// mark it stale. Stale lifecycle data must never present as current
		// eligibility, and a stale row must not offer a retire action.
		prev = retainedProbeEntry(prev)
		outcome.kind = missReused
		outcome.entry = prev
		return outcome
	}
	if alive {
		outcome.kind = missRetained
		outcome.retain = append(outcome.retain, e)
		return outcome // ownership is unresolved; do not publish it as a live daemon
	}
	// The process is confirmed GONE, yet its rendezvous file is still
	// on disk. The rendezvous package writes that file on startup and
	// removes it only on graceful shutdown (rvreg.Registration.Remove);
	// a file surviving its own PID's death means the daemon never got
	// to run that cleanup - a crash, not a normal exit (kata zm6s: a
	// SIGKILLed session read identically to one that finished its
	// task). Surface it as "errored" instead of silently dropping it,
	// using whichever session id the file itself carries - it was
	// written before the daemon could die, so this needs no in-memory
	// history and survives a hub restart discovering an
	// already-stale file just as well as watching the crash live.
	sessionID := envvars.FirstNonEmpty(e.SessionID, e.ThreadID)
	if sessionID == "" {
		// Never resolved an id; nothing to attribute the crash to. The
		// file on disk is pure garbage, so reclaim it instead of
		// rescanning it on every refresh forever. Removal failure is
		// non-fatal (same stance as the List error above): the file
		// just survives until a later refresh. Removal is exact-owned:
		// if a replacement daemon has since reused this PID and
		// rewritten the file, it is not ours to unlink, so the guard's
		// refusal is a normal no-op rather than an error to surface.
		outcome.kind = missReclaim
		return outcome
	}
	if time.Since(e.StartedAt) > crashedFileRetention {
		// Old enough that crash reporting no longer matters: drop the
		// entry and unlink the file so dead-pid rendezvous files stop
		// accumulating forever. Fresh crashes keep the retained
		// "errored" contract below untouched.
		outcome.kind = missReclaim
		outcome.sessionID = sessionID
		return outcome
	}
	crashed := LiveEntry{Entry: e, SessionID: sessionID}
	if had {
		// Prefer the roster's own richer last-seen snapshot (ask/
		// subagent state) when available; a crash always overrides
		// whatever status the daemon last reported before dying. Only
		// carry those fields over when the snapshot belongs to this
		// session: a thread clear rewrites the rendezvous record (new
		// session and workspace ref) under the same PID, and the new
		// session must not inherit the old session's progress or excerpt.
		if prev.SessionID == sessionID {
			crashed = prev
			crashed.Entry = e
			crashed.SessionID = sessionID
		}
	}
	crashed.Status = "errored"
	crashed.Crashed = true
	crashed = retainedProbeEntry(crashed)
	outcome.kind = missCrashed
	outcome.entry = crashed
	outcome.sessionID = sessionID
	return outcome
}

func retainedProbeEntry(entry LiveEntry) LiveEntry {
	entry.ProbeState = appwire.ThreadProbeStateRetained
	entry.ActiveTurnID = ""
	entry.ActiveTurnStartedAt = 0
	entry.Activity = nil
	entry.Lifecycle = nil
	entry.LifecycleFresh = false
	return entry
}

func (r *Roster) refreshOwnership() {
	for {
		r.mu.Lock()
		batch := r.queuedOwnershipRefresh
		r.queuedOwnershipRefresh = nil
		if batch == nil {
			r.ownershipRefreshRunning = false
			r.mu.Unlock()
			return
		}
		r.mu.Unlock()
		batch.err = r.refresh()
		close(batch.done)
	}
}

// List returns all live entries, in display order, as copies: a caller may
// edit the entries or reorder the slice without changing the roster's
// published state. It rebuilds the listing from the published projection on
// every call; a reader that must not pay that follows Listing instead.
func (r *Roster) List() []LiveEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.listLocked()
}

// Listing returns the publication's live entries, in display order, without
// cloning: the slice and its entries are read-only and every reader inside one
// publication shares them. A caller that edits or reorders entries, or whose
// decision needs several facts of the same publication, uses List or Snapshot
// instead.
func (r *Roster) Listing() []LiveEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.listing
}

// ListSnapshot returns Listing together with the publication it belongs to.
//
// Both are read under one lock: the generation never names a publication
// older than the entries it came with, so a caller caching the entries
// against the generation can only rebuild unnecessarily, never serve entries
// older than the generation it recorded.
func (r *Roster) ListSnapshot() ([]LiveEntry, uint64) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.listing, r.publication
}

// RosterSnapshot is one publication's answer to the questions a navigation
// read asks together, taken under one lock so the three cannot describe
// different moments.
type RosterSnapshot struct {
	OwnershipError error
	Live           []LiveEntry
	Unconfirmed    []rendezvous.Entry
	// BySession is the publication's session-keyed view, the map Find answers
	// from. Live may hold several entries naming one session; this holds the
	// one Find would return, so both answers come from the same publication.
	//
	// The map is a copy, the values are not: an entry here shares its slices,
	// maps and pointers with the roster's published state. The values are
	// read-only in both snapshot types, OwnershipSnapshot included: it embeds
	// this struct, so its BySession shares the same nested data. Live is the
	// publication's own read-only listing, and Confirmed is the only entry
	// slice a caller may edit, because CloneLiveEntry copies each one.
	BySession map[string]LiveEntry
}

// OwnershipSnapshot is a RosterSnapshot plus every confirmed process, one per
// PID, before the per-session deduplication Live applies.
//
// It is a separate type because the projection is not free: it deep-copies
// every entry, and navigation snapshots never read it. A caller deciding
// whether a thread has an owner must use this, because two daemons can overlap
// on one session and the entry Live drops may be the one whose workspace ref or
// reported children name the thread.
//
// The embedded snapshot and the projection are both captured under one lock:
// they describe the same publication, so an owner cannot be present in one and
// absent from the other.
type OwnershipSnapshot struct {
	RosterSnapshot
	Confirmed []LiveEntry
}

// Snapshot is OwnershipError, Listing, UnconfirmedEntries and the session-keyed
// view Find answers from, all from one publication. A caller whose decision
// needs several of those facts must take them here together: separate accessors
// read separate publications, and two publications that disagree do not
// establish either answer.
//
// It deliberately carries no per-PID projection: the navigation reads that call
// this do not need one, and building it would clone every entry twice under the
// read lock. Ownership decisions use OwnershipSnapshot.
func (r *Roster) Snapshot() RosterSnapshot {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.snapshotLocked()
}

// OwnershipSnapshot is Snapshot plus the per-PID projection, from the same
// publication. Use it rather than Snapshot when the question is whether a
// daemon owns a ref: Live dedupes by session, so it can omit the process that
// actually holds the ref.
func (r *Roster) OwnershipSnapshot() OwnershipSnapshot {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return OwnershipSnapshot{RosterSnapshot: r.snapshotLocked(), Confirmed: r.confirmedLocked()}
}

// snapshotLocked answers the navigation questions. Live is the publication's
// own read-only listing, so readers of one publication share it; the BySession
// values share the roster's nested data too, in this type and in
// OwnershipSnapshot, which embeds it.
func (r *Roster) snapshotLocked() RosterSnapshot {
	return RosterSnapshot{
		OwnershipError: r.ownershipErr,
		Live:           r.listing,
		Unconfirmed:    slices.Clone(r.unconfirmed),
		BySession:      maps.Clone(r.bySess),
	}
}

// confirmedLocked projects every published entry by PID, before the per-session
// deduplication listLocked applies, and clones each one because the
// caller may edit them.
func (r *Roster) confirmedLocked() []LiveEntry {
	confirmed := make([]LiveEntry, 0, len(r.byPID))
	for _, entry := range r.byPID {
		confirmed = append(confirmed, CloneLiveEntry(entry))
	}
	return confirmed
}

// listLocked builds a listing from the published per-PID projection: one entry
// per session, in display order, cloned so the entries share nothing editable
// with the roster's own state.
func (r *Roster) listLocked() []LiveEntry {
	bySession := make(map[string]LiveEntry, len(r.byPID))
	out := make([]LiveEntry, 0, len(r.byPID))
	for _, e := range r.byPID {
		e = CloneLiveEntry(e)
		sessionID := envvars.FirstNonEmpty(e.SessionID, e.Entry.SessionID, e.ThreadID)
		if sessionID == "" {
			out = append(out, e)
			continue
		}
		if prev, ok := bySession[sessionID]; !ok || preferLiveEntry(e, prev) {
			bySession[sessionID] = e
		}
	}
	for _, e := range bySession {
		out = append(out, e)
	}
	slices.SortStableFunc(out, liveEntryCompare)
	// Clip so the publication's listing has no capacity past its length: a
	// reader that appends to it (navigation appends remote and
	// restart-required rows) must allocate its own backing array instead of
	// writing into the shared one, which happens whenever two PIDs name one
	// session and deduplication leaves capacity to spare.
	return slices.Clip(out)
}

// IsSubagentActive reports whether a live parent daemon currently owns a
// running in-process child. Child IDs remain outside bySess so callers cannot
// mistake the parent's endpoint for an independently routable child daemon.
func (r *Roster) IsSubagentActive(sessionID string) bool {
	_, live := r.SubagentState(sessionID)
	return live
}

// RestartRequired reports whether any live daemon on this roster needs a
// restart (an incompatible build: thread status restart-required). It is the
// direct local scan evener/host/running's health predicate evaluates — under
// the roster's read lock, without List's per-entry clones and sort — and never
// the authenticated-probe path (restartRequiredDaemon), which dials and
// verifies ownership.
func (r *Roster) RestartRequired() bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, entry := range r.byPID {
		if !entry.Crashed && entry.Status == appwire.ThreadStatusRestartRequired {
			return true
		}
	}
	return false
}

// SubagentState resolves a running in-process child's own projected status.
// live is true when a live parent daemon currently lists the child (it is
// non-closed and resumable); the returned state is the child's own reported
// status, or "" when its daemon carried no per-descendant states (an old
// daemon — unknown, NOT settled). Callers deciding what to render should
// keep their pre-states fallback for the "" case.
//
// A crash-retained record keeps the child list its daemon reported before the
// process died, and that daemon runs nothing any more. Skipping those entries
// is what lets a stopped persisted delegate stop reading as daemon-owned the
// moment its parent dies, rather than when crash retention expires.
func (r *Roster) SubagentState(sessionID string) (string, bool) {
	if sessionID == "" {
		return "", false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	entry, ok := r.subagentOwnerLocked(sessionID)
	if !ok {
		return "", false
	}
	return entry.RunningSubagentStates[sessionID], true
}

// SubagentOwner returns the live entry that currently runs sessionID as an
// in-process child, or false when no live daemon lists it. The answer is a
// clone of that owner, and the scan runs under the read lock without the
// clones and sort a Snapshot pays.
func (r *Roster) SubagentOwner(sessionID string) (LiveEntry, bool) {
	if sessionID == "" {
		return LiveEntry{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	entry, ok := r.subagentOwnerLocked(sessionID)
	if !ok {
		return LiveEntry{}, false
	}
	return CloneLiveEntry(entry), true
}

// SubagentOwners maps every session a live daemon currently runs as an
// in-process child to an entry that reports it, from one pass under the read
// lock. bySess keeps child ids out, so a reader answering for many rows asks
// this once instead of SubagentOwner per row. The map is a copy, the entries
// are not: like Snapshot's, they share the roster's published data and are
// read-only.
func (r *Roster) SubagentOwners() map[string]LiveEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.subagentOwnersLocked()
}

// SnapshotWithSubagentOwners is Snapshot plus the child-owner index, from the
// same publication: a request that reports live ownership and child ownership
// for the same rows must not mix two refreshes.
func (r *Roster) SnapshotWithSubagentOwners() (RosterSnapshot, map[string]LiveEntry) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.snapshotLocked(), r.subagentOwnersLocked()
}

// subagentOwnersLocked is SubagentOwners' body. The caller holds the read
// lock, so the returned map shares the roster's published entries.
func (r *Roster) subagentOwnersLocked() map[string]LiveEntry {
	var owners map[string]LiveEntry
	for _, entry := range r.byPID {
		if entry.Crashed {
			continue
		}
		for _, child := range entry.RunningSubagentIDs {
			if child == "" {
				continue
			}
			if owners == nil {
				owners = make(map[string]LiveEntry)
			}
			if _, ok := owners[child]; !ok {
				owners[child] = entry
			}
		}
	}
	return owners
}

// subagentOwnerLocked returns the entry that lists sessionID as a running
// child. The caller holds the read lock, so the result must not escape
// uncloned.
func (r *Roster) subagentOwnerLocked(sessionID string) (LiveEntry, bool) {
	for _, entry := range r.byPID {
		if entry.Crashed {
			continue
		}
		if slices.Contains(entry.RunningSubagentIDs, sessionID) {
			return entry, true
		}
	}
	return LiveEntry{}, false
}

func preferLiveEntry(candidate, current LiveEntry) bool {
	if candidate.Crashed != current.Crashed {
		return !candidate.Crashed
	}
	candidateAppWire := candidate.Protocol == appwire.ProtocolVersion && candidate.Endpoint != "" && candidate.ThreadID != ""
	currentAppWire := current.Protocol == appwire.ProtocolVersion && current.Endpoint != "" && current.ThreadID != ""
	if candidateAppWire != currentAppWire {
		return candidateAppWire
	}
	if !candidate.StartedAt.Equal(current.StartedAt) {
		return candidate.StartedAt.After(current.StartedAt)
	}
	return candidate.PID > current.PID
}

// sameDaemonIdentity compares the process identity of two rendezvous entries
// through the single exact-ownership authority, rendezvous.OwnershipFingerprint.
// A hand-picked field list drifts from that authority (the previous copy here
// omitted WorkingDir and StateDir while including HubToken), so the roster
// would confirm or preserve the wrong owner after an identity change.
func sameDaemonIdentity(a, b rendezvous.Entry) bool {
	return rendezvous.OwnershipFingerprint(a) == rendezvous.OwnershipFingerprint(b)
}

// HasConfirmedEntry reports whether the exact daemon identity has a live route.
func (r *Roster) HasConfirmedEntry(entry rendezvous.Entry) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.hasConfirmedEntry(entry)
}

func (r *Roster) hasConfirmedEntry(entry rendezvous.Entry) bool {
	live, ok := r.byPID[entry.PID]
	if !ok {
		// No live daemon holds this PID: there is no session key to route by,
		// and indexing bySess with the zero-value LiveEntry's empty SessionID
		// would look up an unrelated key instead of failing fast.
		return false
	}
	routed, found := r.bySess[live.SessionID]
	return found && !live.Crashed && routed.PID == entry.PID && sameDaemonIdentity(live.Entry, entry)
}

// RestartRequiredRootRef resolves metadata-only admission from one roster
// snapshot. It never reads persisted ancestry or probes daemon endpoints.
func (r *Roster) RestartRequiredRootRef(rawRef string) (string, bool) {
	ref, err := appwire.ParseRef(rawRef)
	if err != nil || ref.SourceID != appwire.LocalSourceID {
		return "", false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.ownershipErr != nil || len(r.unconfirmed) != 0 {
		return "", false
	}
	aliases := func(entry LiveEntry) []string {
		refs := []string{entry.WorkspaceRef}
		for _, id := range []string{entry.SessionID, entry.Entry.SessionID, entry.ThreadID} {
			if id != "" {
				refs = append(refs, appwire.Ref{SourceID: appwire.LocalSourceID, ThreadID: id}.String())
			}
		}
		return refs
	}
	var owner LiveEntry
	found := false
	for _, entry := range r.byPID {
		if entry.Crashed || (entry.SourceID != "" && entry.SourceID != appwire.LocalSourceID) {
			continue
		}
		ids := aliases(entry)
		if !slices.Contains(ids, rawRef) {
			continue
		}
		if found || entry.Status != appwire.ThreadStatusRestartRequired {
			return "", false
		}
		owner, found = entry, true
	}
	if !found {
		return "", false
	}
	ownerAliases := aliases(owner)
	for _, entry := range r.byPID {
		if entry.PID == owner.PID || entry.Crashed {
			continue
		}
		for _, alias := range aliases(entry) {
			if alias != "" && slices.Contains(ownerAliases, alias) {
				return "", false
			}
		}
	}
	if workspace, err := appwire.ParseRef(owner.WorkspaceRef); err == nil && workspace.SourceID == appwire.LocalSourceID {
		return owner.WorkspaceRef, true
	}
	return appwire.Ref{SourceID: appwire.LocalSourceID, ThreadID: owner.SessionID}.String(), true
}

// Find returns the entry with the given session_id, or false if not present.
func (r *Roster) Find(sessionID string) (LiveEntry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.bySess[sessionID]
	e = CloneLiveEntry(e)
	return e, ok
}

func ensureDir(fs afero.Fs, dir string) error {
	return fs.MkdirAll(dir, 0o700)
}

// Watch blocks: it scans once, then refreshes on every fsnotify event
// except a daemon socket's and at a 5-second tick (cheap belt-and-suspenders
// against missed events).
//
// Cancellation of ctx returns from Watch.
func (r *Roster) Watch(ctx context.Context) error {
	r.Refresh()

	w, err := r.newWatcher()
	if err != nil {
		return err
	}
	defer w.Close() //nolint:errcheck // watcher cleanup; close error is not actionable

	// Add the runDir; create it if absent so the watcher can attach.
	_ = ensureDir(r.fs, r.runDir)
	if err := w.Add(r.runDir); err != nil {
		return err
	}
	if r.watchReadyFn != nil {
		r.watchReadyFn()
	}

	ticker := r.newTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event, ok := <-w.Events():
			if !ok {
				return nil
			}
			// A daemon's socket says nothing its rendezvous entry does not.
			// macOS reports every socket again on each change to the
			// directory, so refreshing for them would probe the whole roster
			// once per daemon.
			if filepath.Ext(event.Name) == rendezvous.SocketExt {
				continue
			}
			r.Refresh()
		case err := <-w.Errors():
			if err != nil {
				componentlog.New("hub").Error("fsnotify error", "dir", r.runDir, "err", err)
			}
			r.Refresh()
		case <-ticker.C():
			r.Refresh()
		}
	}
}

// UnconfirmedEntries returns rendezvous claims whose processes are alive but
// whose daemon identity could not be established. They are not live sessions,
// but callers must not treat their absence from List as proof of released ownership.
func (r *Roster) UnconfirmedEntries() []rendezvous.Entry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Clone(r.unconfirmed)
}

// ResidentEntry is one discovered daemon process identity: the rendezvous
// claim plus, when established, the roster's confirmed view of that same
// process. Confirmed is nil for claims whose process is alive but whose
// ownership could not be verified. A Confirmed entry with Crashed set is
// retained crash evidence, not a resident; the caller decides whether dead
// markers belong in its view.
type ResidentEntry struct {
	Entry     rendezvous.Entry
	Confirmed *LiveEntry
}

// ResidentEntries snapshots every discovered process identity under the
// roster lock: confirmed entries (sorted by PID for determinism) followed by
// unconfirmed claims. It performs no OS process scan and no archive
// filtering, and it clones every slice so callers cannot mutate roster state.
func (r *Roster) ResidentEntries() []ResidentEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]ResidentEntry, 0, len(r.byPID)+len(r.unconfirmed))
	pids := make([]int, 0, len(r.byPID))
	for pid := range r.byPID {
		pids = append(pids, pid)
	}
	slices.Sort(pids)
	for _, pid := range pids {
		live := CloneLiveEntry(r.byPID[pid])
		out = append(out, ResidentEntry{Entry: live.Entry, Confirmed: &live})
	}
	for _, claim := range r.unconfirmed {
		out = append(out, ResidentEntry{Entry: claim})
	}
	return out
}

// liveEntryFromProbe publishes a probe's answer as a roster entry. The shared
// thread-row facts come through LiveEntryThreadFacts and the result copies
// through CloneLiveEntry, so the roster never shares a slice, map or pointer
// with the prober's result, and a row fact added to both types is copied in
// one place.
func liveEntryFromProbe(e rendezvous.Entry, result ProbeResult) LiveEntry {
	// LiveEntryThreadFacts returns a CloneLiveEntry copy, so a field assigned
	// straight from result (PendingEscalations, Watches, and so on) does not
	// alias the probe's copy.
	return LiveEntryThreadFacts(LiveEntry{
		Entry:                 e,
		SessionID:             result.SessionID,
		ActiveTurnID:          result.ActiveTurnID,
		ActiveTurnStartedAt:   result.ActiveTurnStartedAt,
		ProbeState:            appwire.ThreadProbeStateFresh,
		Capabilities:          result.Capabilities,
		CapabilitiesKnown:     result.CapabilitiesKnown,
		RunningSubagentIDs:    result.RunningSubagentIDs,
		subagentsListed:       result.SubagentsListed,
		RunningSubagentStates: result.RunningSubagentStates,
		Lifecycle:             result.Lifecycle,
		LifecycleFresh:        result.LifecycleFresh,
		ChildWatches:          result.ChildWatches,
		ChildQuotaWaits:       result.ChildQuotaWaits,
	}, result)
}

// RefreshEntry confirms one freshly spawned daemon without depending on other
// rendezvous files. Publishing it makes the ordinary source and relay paths
// available for the pending mutation after a successful resume.
func (r *Roster) RefreshEntry(ctx context.Context, entry rendezvous.Entry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if entry.Protocol != appwire.ProtocolVersion || entry.Endpoint == "" {
		return errors.New("spawned daemon has no current protocol endpoint")
	}
	r.mu.Lock()
	r.refreshGen++
	generation := r.refreshGen
	r.mu.Unlock()
	results := make(chan ProbeResult, 1)
	go func() {
		if r.prober == nil {
			results <- ProbeResult{OK: true, SessionID: envvars.FirstNonEmpty(entry.SessionID, entry.ThreadID)}
		} else {
			results <- r.prober.Probe(entry)
		}
	}()
	var result ProbeResult
	select {
	case <-ctx.Done():
		return ctx.Err()
	case result = <-results:
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !result.OK || result.SessionID == "" {
		return fmt.Errorf("cannot confirm spawned daemon %s", entry.SessionID)
	}
	return r.publishConfirmedEntry(entry, result, generation)
}

// ReadSpawnedThread confirms a fresh endpoint through the caller's direct read.
// Initial delivery does not depend on collecting the full status inventory.
func (r *Roster) ReadSpawnedThread(ctx context.Context, entry rendezvous.Entry, read func(context.Context) (appwire.ThreadReadResponse, error)) (appwire.ThreadReadResponse, error) {
	r.mu.Lock()
	r.refreshGen++
	generation := r.refreshGen
	r.mu.Unlock()
	response, err := read(ctx)
	if err != nil {
		return response, err
	}
	if err := ctx.Err(); err != nil {
		return response, err
	}
	root := response.Thread
	if entry.Protocol != appwire.ProtocolVersion || entry.Endpoint == "" || root.ID != entry.ThreadID || statusThreadID(root) == "" || (entry.SessionID != "" && statusThreadID(root) != entry.SessionID) {
		return response, errors.New("spawned daemon read did not confirm its identity")
	}
	result := ProbeResultFromThread(root)
	result.OK = true
	if root.Evener.Diagnostics != nil {
		result.RunningSubagentStates = subagentStatesFromDelegates(root.Evener.Diagnostics)
		for childID := range result.RunningSubagentStates {
			result.RunningSubagentIDs = append(result.RunningSubagentIDs, childID)
		}
		slices.Sort(result.RunningSubagentIDs)
	}
	return response, r.publishConfirmedEntry(entry, result, generation)
}

func (r *Roster) canPublishSupersededEntryLocked(entry rendezvous.Entry, sessionID string, generation uint64) bool {
	if generation < r.entryPublishedGen[entry.PID] {
		return false
	}
	if generation >= r.scanPublishedGen {
		return true
	}
	if _, hasPID := r.byPID[entry.PID]; hasPID {
		return false
	}
	if routed, hasSess := r.bySess[sessionID]; hasSess && !routed.Crashed && routed.PID != entry.PID {
		return false
	}
	diskClaim, ok := r.unconfirmedDisk[entry.PID]
	return ok && sameDaemonIdentity(diskClaim, entry)
}

func (r *Roster) publishConfirmedEntry(entry rendezvous.Entry, result ProbeResult, generation uint64) error {
	live := liveEntryFromProbe(entry, result)
	r.mu.Lock()
	if generation < r.publishedGen || generation < r.entryPublishedGen[entry.PID] {
		if r.hasConfirmedEntry(entry) {
			r.mu.Unlock()
			return nil
		}
		if !r.canPublishSupersededEntryLocked(entry, live.SessionID, generation) {
			r.mu.Unlock()
			return fmt.Errorf("spawned daemon %s confirmation superseded without a route", live.SessionID)
		}
	}
	bySess, byPID := maps.Clone(r.bySess), maps.Clone(r.byPID)
	if old, ok := byPID[entry.PID]; ok && bySess[old.SessionID].PID == entry.PID {
		// A prior session on the same PID leaves the listing here, and
		// publishListingLocked announces it exactly as a refresh would.
		delete(bySess, old.SessionID)
	}
	// The confirmed daemon supersedes any crashed predecessor for its
	// session: drop the dead PID from the listing and unlink its file once the
	// lock is released, so a clean retirement cannot resurface the crash.
	var superseded []rendezvous.Entry
	for pid, old := range byPID {
		if !old.Crashed || !daemonprocess.Supersedes(live.SessionID, live.PID, live.StateDir, old.Entry) {
			continue
		}
		delete(byPID, pid)
		superseded = append(superseded, old.Entry)
	}
	bySess[live.SessionID], byPID[entry.PID] = live, live
	unconfirmed := make([]rendezvous.Entry, 0, len(r.unconfirmed))
	for _, claim := range r.unconfirmed {
		if claim.PID != entry.PID {
			unconfirmed = append(unconfirmed, claim)
		}
	}
	publication := r.publishListingLocked(bySess, byPID, unconfirmed, nil)
	delete(r.unconfirmedDisk, entry.PID)
	r.entryPublishedGen[entry.PID] = generation
	r.mu.Unlock()
	publication.fire()
	for _, old := range superseded {
		if r.runDir != "" {
			_ = rendezvous.RemoveIfOwned(r.runDir, old)
		}
	}
	return nil
}
