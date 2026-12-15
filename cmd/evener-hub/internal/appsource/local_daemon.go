package appsource

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appitempaging"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/internal/httpguard"
	"primeradiant.com/evener/rendezvous"
)

type LocalDaemonSource struct {
	sessionToolsFactory     func(appwire.SessionBinding) (appwire.SessionHubClient, error)
	sessionToolsHubID       func() (string, error)
	sessionToolsPoke        chan struct{}
	sessionToolsMu          sync.Mutex
	sessionToolsLifetime    context.Context
	sessionToolsConnections map[string]sessionToolsLiveConnection
	sourceID                string
	entries                 func() []LocalDaemonEntry
	client                  *http.Client
	dial                    appwireDialFunc
	// identifyEntry reports whether the process a roster entry names is the
	// daemon that wrote it. Production uses daemonprocess.IdentifyEntry;
	// same-package tests may substitute the OS inspection.
	identifyEntry func(rendezvous.Entry) daemonprocess.Identity

	itemPagingLocks keyedMutexRegistry
	itemSnapshots   *itemSnapshotStateCache

	callsMu sync.Mutex
	calls   map[daemonIdentity]*daemonCalls

	relayMu       sync.Mutex
	relaySessions map[string]*relaySession
	legacyRelays  map[string]legacyRelayRead
}

var _ RelaySessionSource = (*LocalDaemonSource)(nil)
var _ RelaySessionRoutePublicationLease = (*relaySessionLease)(nil)

type legacyRelayRead struct {
	lease   RelaySessionLease
	handoff RelayHandoff
	stop    func() bool
}

type LocalDaemonEntry struct {
	Entry     rendezvous.Entry
	SessionID string
	Status    string
	// ActiveTurnID and ActiveTurnStartedAt are volatile facts from the latest
	// successful local probe. Retained, crashed, remote, and alias rows leave
	// them empty.
	ActiveTurnID        string
	ActiveTurnStartedAt int64
	ProbeState          appwire.ThreadProbeState
	Activity            *appwire.ThreadActivity
	Crashed             bool
	// ReadOnlyAlias addresses an in-process descendant through its owner's
	// daemon. It is valid for reads/subscriptions only; mutation methods must not
	// accidentally apply a child-targeted request to the owning root session.
	ReadOnlyAlias bool
	// OwnerSessionID is the owning root session's ID, set only when
	// ReadOnlyAlias is true. threadFromEntry uses it to populate
	// Evener.ParentRef so hub views can trace a subagent back to its root
	// (ledger #112).
	OwnerSessionID string
	// PendingAsk mirrors hubcore.LiveEntry.PendingAsk — true while the daemon
	// reports an unanswered ask_user question. threadFromEntry carries it into
	// appwire.EvenerThread.AskPending so the TUI's per-row ask marker (Task 29)
	// sees it when attaching through the hub.
	PendingAsk bool
	// AwaitingAnswer mirrors hubcore.LiveEntry.AwaitingAnswer — true while the
	// daemon reports a send_and_await_answer raise still awaiting the human's
	// reply. threadFromEntry carries it into EvenerThread.AwaitingAnswer.
	AwaitingAnswer bool
	// Manager mirrors hubcore.LiveEntry.Manager — the session's own start-time
	// Manager property as its daemon projects it. threadFromEntry carries it
	// into EvenerThread.Manager so hub views read the session's own property,
	// never a hub-side record.
	Manager bool
	// PendingEscalation marks a native or ACP approval. It also blocks Clear
	// when the source must project capabilities without a probe.
	PendingEscalation bool
	// PendingEscalations mirrors hubcore.LiveEntry.PendingEscalations: the
	// blocked escalation cards in raise order. threadFromEntry carries them into
	// appwire.EvenerThread.PendingEscalations, so a controller hub listing this
	// hub's sessions sees the approval that thread/read already shows.
	PendingEscalations []appwire.SandboxEscalationRequested
	// PendingQuestion mirrors hubcore.LiveEntry.PendingQuestion: the root's
	// first pending question (S1b). threadFromEntry carries it into
	// appwire.EvenerThread.PendingQuestion, so a controller hub listing this
	// hub's sessions names the question as a local probe would. A read-only
	// alias has none.
	PendingQuestion *appwire.PendingQuestion
	PendingAskState *appwire.PendingAskState
	// Failure mirrors hubcore.LiveEntry.Failure: the summary of the failed turn
	// the root rests on (S1c). threadFromEntry carries it into
	// appwire.EvenerThread.Failure, so a controller hub says why a remote
	// session failed. A read-only alias has none.
	Failure *appwire.ThreadFailure
	// RunningJobs carries the roster's non-terminal, non-agent work into the
	// typed thread diagnostics consumed by hub and TUI status views.
	RunningJobs []appwire.EvenerJobInfo
	// CompletedJobs carries the recent terminal non-agent jobs into the same
	// typed diagnostics snapshot for local compatibility consumers.
	CompletedJobs []appwire.EvenerJobInfo
	// Watches carries the roster's live watches into the same typed thread
	// diagnostics the hub navigation path already projects, so local AppWire
	// clients see watch state too. A root entry holds the root session's own
	// watches; a read-only descendant alias holds the child's own watches,
	// copied from LiveEntry.ChildWatches by the hub entry builder. threadFromEntry
	// emits a watch-only diagnostics block for such an alias even though its
	// other diagnostics (jobs) stay suppressed.
	Watches []appwire.EvenerWatchInfo
	// Capabilities carries the daemon's own Evener capability set when the
	// roster's probe (or a spawned daemon's confirming read) captured one.
	// threadFromEntry then mirrors the daemon's answer instead of the fallback
	// approximation, so a list row agrees with the ThreadRead of the same
	// session (#1840). CapabilitiesKnown false means no answer was captured
	// and the fallback takes over.
	Capabilities      appwire.ThreadCapabilities
	CapabilitiesKnown bool
	// Subagents mirrors hubcore.LiveEntry.Subagents: the root's whole-tree
	// subagent tally (S3). threadFromEntry carries it into
	// appwire.EvenerThread.Subagents when the tree has a subagent. A read-only
	// alias has none.
	Subagents appwire.SubagentTally
	// LastTurnEndedAt mirrors hubcore.LiveEntry.LastTurnEndedAt in Unix
	// milliseconds: when the root's last turn ended (S4). threadFromEntry
	// carries it into appwire.EvenerThread.LastTurnEndedAt so a controller
	// reading this hub can tell Finished from Idle. A read-only alias has none.
	LastTurnEndedAt int64
	// LastMessage mirrors hubcore.LiveEntry.LastMessage: the opening of the
	// root's last agent message (S1d). threadFromEntry carries it into
	// appwire.EvenerThread.LastMessage. A read-only alias has none.
	LastMessage string
	// Tasks mirrors hubcore.LiveEntry.Tasks: the root's task-list progress
	// (S13b). threadFromEntry carries a copy into appwire.EvenerThread.Tasks,
	// so a controller hub shows a remote session's task line. nil means the
	// daemon cannot read its task state; a read-only alias has none.
	Tasks *appwire.TaskAggregate
	// CurrentModel mirrors hubcore.LiveEntry.CurrentModel: the model the root
	// runs now (S17). threadFromEntry puts it in appwire.Thread.ModelProvider
	// ahead of the embedded Entry's Model, the one the root started on, so a
	// controller hub names a remote session's model after a switch. A
	// read-only alias has none.
	CurrentModel string
}

func NewLocalDaemonSource(sourceID string, entries func() []rendezvous.Entry, client *http.Client) *LocalDaemonSource {
	return NewLocalDaemonSourceWithEntries(sourceID, func() []LocalDaemonEntry {
		if entries == nil {
			return nil
		}
		raw := entries()
		out := make([]LocalDaemonEntry, 0, len(raw))
		for _, entry := range raw {
			out = append(out, LocalDaemonEntry{Entry: entry})
		}
		return out
	}, client)
}

// AnnounceDaemonGone tells the subscribers of the daemon that wrote entry that
// it has left for good: the roster saw its process or its rendezvous file go.
// The daemon's own close frame is not guaranteed to reach them (it may be
// revoked with the connection), and nothing else would. A daemon nobody is
// relaying has nobody to tell. sessionID is the session the roster resolved
// for the entry - a legacy entry names none of its own, and its relay session
// is keyed by the resolved one.
func (s *LocalDaemonSource) AnnounceDaemonGone(entry rendezvous.Entry, sessionID string) {
	if sessionID != "" {
		entry.SessionID = sessionID
	}
	ref, err := s.relaySessionRef(entry)
	if err != nil {
		return
	}
	s.relayMu.Lock()
	session := s.relaySessions[ref.String()]
	s.relayMu.Unlock()
	if session != nil {
		session.publishDaemonGoneResync()
	}
}

// InvalidateDaemonRelay drops the canonical relay connection that reaches
// entry's daemon after a resume has replaced it. The relay session is keyed by
// the workspace ref the replacement shares, so without this the next
// subscribed read or send reuses the superseded daemon's socket even though
// the roster now names the replacement.
func (s *LocalDaemonSource) InvalidateDaemonRelay(entry rendezvous.Entry) {
	ref, err := s.relaySessionRef(entry)
	if err != nil {
		return
	}
	s.relayMu.Lock()
	session := s.relaySessions[ref.String()]
	s.relayMu.Unlock()
	if session != nil {
		session.invalidateConnection()
	}
}

func NewLocalDaemonSourceWithEntries(sourceID string, entries func() []LocalDaemonEntry, client *http.Client) *LocalDaemonSource {
	if sourceID == "" {
		sourceID = appwire.LocalSourceID
	}
	return &LocalDaemonSource{
		sourceID:      sourceID,
		entries:       entries,
		client:        client,
		dial:          defaultAppwireDial,
		identifyEntry: daemonprocess.IdentifyDial,
		itemSnapshots: newItemSnapshotStateCache(defaultItemSnapshotStateEntries),
		relaySessions: map[string]*relaySession{},
		legacyRelays:  map[string]legacyRelayRead{},
	}
}

func (s *LocalDaemonSource) ID() string {
	return s.sourceID
}

type sessionToolsLiveConnection struct {
	binding   appwire.SessionBinding
	transport appwire.Transport
	// epoch is the relay connection that published the binding. The binding
	// lives exactly as long as that connection: the daemon cancels it when
	// the connection closes, and the next dial negotiates a fresh one.
	epoch uint64
}

// SetSessionTools is installed before any source connection starts. It does not
// accept a caller identity from tool parameters or from a cold alias.
func (s *LocalDaemonSource) SetSessionTools(factory func(appwire.SessionBinding) (appwire.SessionHubClient, error), hubID func() (string, error)) {
	s.sessionToolsFactory = factory
	s.sessionToolsHubID = hubID
	s.sessionToolsPoke = make(chan struct{}, 1)
	s.sessionToolsConnections = map[string]sessionToolsLiveConnection{}
}

func (s *LocalDaemonSource) SessionToolsThread(binding appwire.SessionBinding) (appwire.Thread, error) {
	for _, entry := range s.entries() {
		if !localDaemonEntryRouteEligible(entry, false) {
			continue
		}
		thread := s.threadFromEntry(entry)
		if thread.Evener.Ref == binding.Ref && thread.Evener.InstanceID == binding.InstanceID {
			return thread, nil
		}
	}
	return appwire.Thread{}, appwire.SessionUnavailable("runtime binding no longer names a discovered live session")
}

func (s *LocalDaemonSource) ReconcileSessionTools() {
	if s.sessionToolsPoke == nil {
		return
	}
	select {
	case s.sessionToolsPoke <- struct{}{}:
	default:
	}
}

// RunSessionTools holds demand on the existing canonical relay, whose recovery
// owner reconnects even when the roster's identity has not changed.
func (s *LocalDaemonSource) RunSessionTools(ctx context.Context) {
	if s.sessionToolsFactory == nil {
		return
	}
	s.sessionToolsMu.Lock()
	s.sessionToolsLifetime = ctx
	s.sessionToolsMu.Unlock()
	type held struct {
		lease  RelaySessionRoutePublicationLease
		cancel context.CancelFunc
	}
	leases := map[string]held{}
	var workers sync.WaitGroup
	defer func() {
		for _, hold := range leases {
			hold.cancel()
			hold.lease.Close()
		}
		s.sessionToolsMu.Lock()
		var transports []appwire.Transport
		for ref, connection := range s.sessionToolsConnections {
			transports = append(transports, connection.transport)
			delete(s.sessionToolsConnections, ref)
		}
		s.sessionToolsMu.Unlock()
		for _, transport := range transports {
			_ = transport.Close()
		}
		workers.Wait()
	}()
	s.ReconcileSessionTools()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.sessionToolsPoke:
		}
		wanted := s.sessionToolsWanted()
		s.sessionToolsMu.Lock()
		var stale []appwire.Transport
		hubID, _ := s.sessionToolsHubID()
		for ref, connection := range s.sessionToolsConnections {
			if wanted[ref].Evener.InstanceID != connection.binding.InstanceID || hubID != connection.binding.HubID {
				stale = append(stale, connection.transport)
				delete(s.sessionToolsConnections, ref)
			}
		}
		s.sessionToolsMu.Unlock()
		for _, transport := range stale {
			_ = transport.Close()
		}
		for ref, hold := range leases {
			if _, ok := wanted[ref]; !ok {
				hold.cancel()
				hold.lease.Close()
				delete(leases, ref)
			}
		}
		for raw := range wanted {
			if _, ok := leases[raw]; ok {
				continue
			}
			ref, err := appwire.ParseRef(raw)
			if err != nil {
				continue
			}
			lease, err := s.AcquireRelaySession(ref)
			if err != nil {
				continue
			}
			life, cancel := context.WithCancel(ctx)
			feed, err := lease.Listen(life)
			if err != nil {
				cancel()
				lease.Close()
				continue
			}
			leases[raw] = held{lease: lease, cancel: cancel}
			workers.Go(func() {
				for delivery := range feed {
					if delivery.Acknowledge != nil {
						delivery.Acknowledge()
					}
				}
			})
			workers.Go(func() {
				// Retention keeps the canonical relay connected without
				// subscribing: the daemon's subscriber count must stay zero
				// for a session no one watches, or its curable sandbox
				// denials raise approval cards nobody can answer.
				read, err := lease.Read(life, appwire.ThreadReadParams{Ref: raw})
				if err == nil {
					if read.Handoff != nil {
						read.Handoff.Prepare()
						read.Handoff.Commit()
					}
					return
				}
				// Reuse the relay's paced recovery for first-dial failures too.
				if l, ok := lease.(*relaySessionLease); ok {
					l.session.mu.Lock()
					start := !l.session.closed && l.session.claimRecoveryLocked()
					l.session.mu.Unlock()
					if start {
						l.session.recoverCanonicalFeed()
					}
				}
			})
		}
	}
}

func (s *LocalDaemonSource) sessionToolsWanted() map[string]appwire.Thread {
	wanted := map[string]appwire.Thread{}
	for _, entry := range s.entries() {
		if localDaemonEntryRouteEligible(entry, false) {
			thread := s.threadFromEntry(entry)
			wanted[thread.Evener.Ref] = thread
		}
	}
	return wanted
}

func (s *LocalDaemonSource) ResolveRelaySession(params appwire.ThreadReadParams) (appwire.Ref, error) {
	canonical, _, err := s.ResolveRelaySessionWithAdmission(params)
	return canonical, err
}

// ResolveRelaySessionWithAdmission derives both identities from one inventory
// entry. A descendant owns its admission even when it shares the root relay.
func (s *LocalDaemonSource) ResolveRelaySessionWithAdmission(params appwire.ThreadReadParams) (appwire.Ref, string, error) {
	item, err := s.localEntryForRefMode(params.Ref, params.ThreadID, true)
	if err != nil {
		return appwire.Ref{}, "", err
	}
	canonical, err := s.relaySessionRef(localDaemonRendezvousEntry(item))
	if err != nil {
		return appwire.Ref{}, "", err
	}
	owner := canonical.String()
	if item.ReadOnlyAlias {
		owner = (appwire.Ref{SourceID: s.sourceID, ThreadID: localDaemonThreadID(item)}).String()
	}
	return canonical, owner, nil
}

// ResolveSubscriptionAdmission preserves stable/current root aliases while
// keeping read-only descendants distinct from their shared relay session.
func (s *LocalDaemonSource) ResolveSubscriptionAdmission(params appwire.ThreadReadParams) (appwire.Ref, error) {
	_, owner, err := s.ResolveRelaySessionWithAdmission(params)
	if err != nil {
		return appwire.Ref{}, err
	}
	return appwire.ParseRef(owner)
}

// relayEntry may refresh an endpoint, but a canonical key cannot fall back to
// a newly reassociated current-ID alias with a different semantic owner.
func (s *LocalDaemonSource) relayEntry(ref appwire.Ref) (rendezvous.Entry, error) {
	entry, err := s.entryForReadRef(ref.String(), "")
	if err != nil {
		return rendezvous.Entry{}, err
	}
	canonical, err := s.relaySessionRef(entry)
	if err != nil {
		return rendezvous.Entry{}, err
	}
	if canonical != ref {
		return rendezvous.Entry{}, appwire.SessionUnavailable("relay session identity changed")
	}
	return entry, nil
}

func (s *LocalDaemonSource) relaySessionRef(entry rendezvous.Entry) (appwire.Ref, error) {
	threadID := entry.ThreadID
	if entry.SessionID != "" {
		threadID = entry.SessionID
	}
	ref, err := appwire.ParseRef(localDaemonWorkspaceRef(s.sourceID, entry, threadID))
	if err != nil {
		return appwire.Ref{}, appwire.SessionUnavailable("local daemon returned an empty workspace ref")
	}
	return ref, nil
}

func (s *LocalDaemonSource) AcquireRelaySession(ref appwire.Ref) (RelaySessionRoutePublicationLease, error) {
	if ref.SourceID != s.sourceID || ref.String() == "" {
		return nil, appwire.SessionUnavailable("invalid relay session ref")
	}
	_, err := s.relayEntry(ref)
	if err != nil {
		return nil, err
	}
	key := ref.String()

	s.relayMu.Lock()
	session := s.relaySessions[key]
	if session != nil {
		if lease := session.acquire(); lease != nil {
			s.relayMu.Unlock()
			return lease, nil
		}
		delete(s.relaySessions, key)
		session = nil
	}
	if session == nil {
		created := newRelaySession(
			func(ctx context.Context, epoch uint64, observe func(uint64, appwire.Message, error)) (*appwire.Client, appwire.Transport, error) {
				currentEntry, resolveErr := s.relayEntry(ref)
				if resolveErr != nil {
					return nil, nil, resolveErr
				}
				transport, dialErr := s.dialDaemon(ctx, currentEntry)
				if dialErr != nil {
					if callerErr := ctx.Err(); callerErr != nil {
						return nil, nil, callerErr
					}
					return nil, nil, localDaemonDialError(dialErr)
				}
				client := appwire.NewClient(transport)
				client.SetLogger(hubLog)
				var binding appwire.SessionBinding
				s.sessionToolsMu.Lock()
				bindingLifetime := s.sessionToolsLifetime
				s.sessionToolsMu.Unlock()
				if s.sessionToolsFactory != nil && (bindingLifetime == nil || bindingLifetime.Err() == nil) {
					hubID, hubErr := s.sessionToolsHubID()
					if hubErr == nil {
						binding = appwire.SessionBinding{Ref: ref.String(), InstanceID: currentEntry.SessionID, HubID: hubID, BindingID: rand.Text()}
						owner, ownerErr := s.sessionToolsFactory(binding)
						if ownerErr == nil {
							client.SetSessionTools(binding, owner)
						} else {
							binding.BindingID = ""
							binding.HubID = ""
						}
					}
				}
				client.SetOrderedFrameHandler(func(message appwire.Message, err error) {
					observe(epoch, message, err)
				})
				client.Start(ctx)
				if initializeErr := initializeDaemonClient(ctx, client, appwire.Capabilities{SessionTools: binding.BindingID != ""}); initializeErr != nil {
					_ = transport.Close()
					return nil, nil, initializeErr
				}
				if binding.BindingID != "" {
					if !client.Features().SessionTools {
						// Keep HubID stable so reconciliation does not recycle this connection.
						binding.BindingID = ""
					} else if bindErr := client.BindSessionTools(ctx); bindErr == nil {
						s.sessionToolsMu.Lock()
						if bindingLifetime != nil && bindingLifetime.Err() != nil {
							s.sessionToolsMu.Unlock()
							_ = transport.Close()
							return nil, nil, bindingLifetime.Err()
						}
						s.sessionToolsMu.Unlock()
					} else {
						binding.BindingID = ""
						binding.HubID = ""
					}
				}
				if s.sessionToolsFactory != nil {
					binding.Ref = ref.String()
					binding.InstanceID = currentEntry.SessionID
					s.sessionToolsMu.Lock()
					s.sessionToolsConnections[ref.String()] = sessionToolsLiveConnection{binding: binding, transport: transport, epoch: epoch}
					s.sessionToolsMu.Unlock()
					// Reconcile a failed binding or a daemon identity that changed
					// while this connection was being established.
					s.ReconcileSessionTools()
				}
				return client, transport, nil
			},
			func(idle *relaySession) {
				s.relayMu.Lock()
				if s.relaySessions[key] == idle {
					delete(s.relaySessions, key)
				}
				s.relayMu.Unlock()
			},
		)
		session = created
		s.relaySessions[key] = session
	}
	lease := session.acquire()
	s.relayMu.Unlock()
	if lease == nil {
		return nil, appwire.SessionUnavailable("relay session retired during acquisition")
	}
	return lease, nil
}

// SessionToolsSupported reports support negotiated by the live relay
// connection that serves the target. Descendant sessions share the root
// daemon's relay, so the target resolves through the same canonical mapping
// the read path uses before the session is looked up. known is false until
// the target is serving.
func (s *LocalDaemonSource) SessionToolsSupported(target appwire.Ref) (supported, known bool) {
	if target.SourceID != s.sourceID {
		return false, false
	}
	ref, err := s.ResolveRelaySession(appwire.ThreadReadParams{Ref: target.String()})
	if err != nil {
		return false, false
	}
	s.relayMu.Lock()
	session := s.relaySessions[ref.String()]
	s.relayMu.Unlock()
	if session == nil {
		return false, false
	}
	return session.SessionToolsSupported()
}

// acquireRelaySession preserves the old parameter-based source call sites while
// keeping canonical resolution separate from relay session acquisition.
func (s *LocalDaemonSource) acquireRelaySession(params appwire.ThreadReadParams) (RelaySessionLease, error) {
	ref, err := s.ResolveRelaySession(params)
	if err != nil {
		return nil, err
	}
	return s.AcquireRelaySession(ref)
}

func (s *LocalDaemonSource) ListThreads(ctx context.Context, _ appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
	if err := ctx.Err(); err != nil {
		return appwire.ThreadListResponse{}, err
	}
	out := appwire.ThreadListResponse{}
	for _, entry := range s.listedEntries() {
		if err := ctx.Err(); err != nil {
			return appwire.ThreadListResponse{}, err
		}
		out.Data = append(out.Data, s.threadFromEntryAt(entry, threadListBuiltAt(ctx)))
	}
	if err := ctx.Err(); err != nil {
		return appwire.ThreadListResponse{}, err
	}
	slices.SortStableFunc(out.Data, localThreadCompare)
	if err := ctx.Err(); err != nil {
		return appwire.ThreadListResponse{}, err
	}
	return out, nil
}

func (s *LocalDaemonSource) ReadThread(ctx context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	if params.Subscribe {
		lease, err := s.acquireRelaySession(params)
		if err != nil {
			return appwire.ThreadReadResponse{}, err
		}
		result, err := lease.Read(ctx, params)
		if err != nil {
			lease.Close()
			return appwire.ThreadReadResponse{}, err
		}
		target, parseErr := appwire.ParseRef(result.Response.Thread.Evener.Ref)
		if parseErr != nil {
			target, parseErr = appwire.ParseRef(params.Ref)
		}
		if supported, known := s.SessionToolsSupported(target); parseErr == nil && known {
			result.Response.TargetSessionToolsSupported = &supported
		}
		key := result.Response.Thread.Evener.Ref
		if key == "" {
			key = relaySessionKey(s.sourceID, params.Ref, params.ThreadID)
		}
		s.relayMu.Lock()
		previous := s.legacyRelays[key]
		pending := legacyRelayRead{lease: lease, handoff: result.Handoff}
		pending.stop = context.AfterFunc(ctx, func() {
			s.relayMu.Lock()
			current := s.legacyRelays[key]
			if current.lease == lease {
				delete(s.legacyRelays, key)
			}
			s.relayMu.Unlock()
			if current.lease == lease {
				current.handoff.Abort()
				current.lease.Close()
			}
		})
		s.legacyRelays[key] = pending
		s.relayMu.Unlock()
		if previous.handoff != nil {
			if previous.stop != nil {
				previous.stop()
			}
			previous.handoff.Abort()
			previous.lease.Close()
		}
		return result.Response, nil
	}
	entry, err := s.entryForReadRef(params.Ref, params.ThreadID)
	if err != nil {
		return appwire.ThreadReadResponse{}, err
	}
	return s.readThreadWindowPages(ctx, entry, params)
}

const (
	// localDaemonWindowTransferBudgetFloor and ...BudgetMax mirror the packer's
	// own clamp of the requested window budget (cmd/evener-hub's
	// transcriptWindowBudgetFloorBytes and transcriptWindowMaximumContentBudget).
	// This package cannot import the hub package that owns them. The source
	// collects at least this much selected content before it stops paging, so a
	// stopped page always holds more than the packer can serve and the packer
	// trims it into the normal withheld-turn continuation.
	localDaemonWindowTransferBudgetFloor   = 16 << 10
	localDaemonWindowTransferBudgetDefault = 192 << 10
	localDaemonWindowTransferBudgetMax     = 224 << 10
	// localDaemonWindowTransferMaxPages bounds a latest-window walk whose pages
	// hold no selected content. The hub reports the rest as withheld turns, so a
	// small page with a continuation is better than an unbounded walk.
	localDaemonWindowTransferMaxPages = 64
)

// readThreadWindowPages walks the daemon's bounded window transfer pages and
// merges only as many as the packer needs. The daemon returns one bounded page
// and names the turns it withheld; the source requests the next page from that
// boundary until the requested content is gathered or the window ends. A
// daemon that does not page (Window nil) is read exactly as before.
func (s *LocalDaemonSource) readThreadWindowPages(ctx context.Context, entry rendezvous.Entry, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	if params.TurnWindow == nil || !params.IncludeTurns {
		return s.ReadThreadAtEntry(ctx, entry, params)
	}
	var merged appwire.ThreadReadResponse
	err := s.withClient(ctx, entry, func(ctx context.Context, client *appwire.Client) error {
		if outlineUnsupportedForPeer(client.Features(), params.ItemsView) {
			return appwire.OutlineUnsupported()
		}
		params.ItemLimit = clampLegacyItemLimit(client.Features(), params.ItemLimit)
		var readErr error
		merged, readErr = readThreadWindowTransfer(ctx, client, params)
		if readErr != nil {
			return readErr
		}
		supported := client.Features().SessionTools
		merged.TargetSessionToolsSupported = &supported
		return nil
	})
	return merged, err
}

// readThreadWindowTransfer walks a daemon's bounded window pages on one
// connection. The daemon returns one bounded page and names the turns it
// withheld; this reads the next page from that boundary until the content the
// packer needs is gathered or the window ends. A page that ends inside one turn
// names its resume position, and the walk gathers that turn whole before it
// reports any of it withheld: the packer withholds whole turns, so a fragment
// short of its turn's end would lose the remainder. A daemon that does not page
// (Window nil) is read exactly once, as before.
func readThreadWindowTransfer(ctx context.Context, client *appwire.Client, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	if params.TurnWindow == nil || !params.IncludeTurns {
		return client.ThreadRead(ctx, params)
	}
	var merged appwire.ThreadReadResponse
	var turns []appwire.Turn
	var pending *appwire.ThreadWindowResult
	started := false
	target := localDaemonWindowTransferTarget(params.WindowBudgetBytes)
	selector := *params.TurnWindow
	prepend := selector.Since == ""
	scope := selector
	var scopePage appwire.ThreadReadResponse
	var resume *appwire.ThreadWindowTransfer
	pages := 0
	for {
		pageParams := params
		pageParams.WindowTransfer = resume
		if resume != nil {
			pageParams.TurnWindow = &appwire.ThreadTurnWindow{Turn: resume.TurnID}
		} else {
			pageParams.TurnWindow = &selector
		}
		if pages > 0 {
			// The relay's first read holds the subscription; the rest only
			// continue the same snapshot.
			pageParams.Subscribe = false
		}
		page, err := client.ThreadRead(ctx, pageParams)
		if err != nil {
			if resume != nil && started && localDaemonWindowTransferRefused(err) {
				// An invalid resume is a daemon that predates the field
				// rejecting it, or a boundary the transcript moved under.
				// Keep the pages already gathered: failing the whole read
				// would serve nothing.
				break
			}
			return appwire.ThreadReadResponse{}, err
		}
		pages++
		if started && merged.Snapshot != nil && page.Snapshot != nil &&
			localDaemonSourceIncarnation(merged.Snapshot.Incarnation) != localDaemonSourceIncarnation(page.Snapshot.Incarnation) {
			// The history line was replaced between pages. Mixing the two
			// snapshots would serve one window from two transcripts; keep the
			// page already read and let its withheld turns continue.
			break
		}
		if !started {
			merged = page
			started = true
		}
		if prepend {
			turns, err = localDaemonMergeWindowTurns(turns, page.Thread.Turns, true)
		} else {
			turns, err = localDaemonMergeWindowTurns(turns, page.Thread.Turns, false)
		}
		if err != nil {
			return appwire.ThreadReadResponse{}, err
		}
		if resume == nil {
			scope = selector
			scopePage = page
			pending = nil
			if page.Window != nil && page.Window.WithheldTurns > 0 {
				pending = page.Window
			}
		}
		if pages >= localDaemonWindowTransferMaxPages {
			break
		}
		if next := localDaemonWindowTransferResume(page, prepend); next != nil {
			resume = next
			continue
		}
		if resume != nil {
			// The turn this page resumed is complete now; the rest of the
			// window continues from the turn-level page that cut it.
			resume = nil
			if pending == nil {
				break
			}
			if localDaemonWindowSelectedBytes(turns, params.ThreadWindowParams) >= target {
				break
			}
			next, ok := localDaemonNextWindowPage(scope, scopePage)
			if !ok {
				break
			}
			selector = next
			continue
		}
		if pending == nil {
			break
		}
		enough := localDaemonWindowSelectedBytes(turns, params.ThreadWindowParams) >= target
		if enough && params.TurnWindow.Latest == 0 && len(turns) < 2 {
			// The packer trims a page it cannot fit, but it serves a lone turn
			// whole. Only a latest window can report a source-withheld rest, so
			// every other window needs a second fetched turn to resume from.
			enough = false
		}
		if enough {
			break
		}
		next, ok := localDaemonNextWindowPage(selector, page)
		if !ok {
			break
		}
		selector = next
	}
	merged.Thread.Turns = turns
	merged.Window = pending
	return merged, nil
}

// localDaemonWindowTransferRefused reports the invalid-parameter answer a
// resume page gets: an older daemon's strict-decode rejection of a parameter
// it does not know, or a stale boundary the transcript moved under.
func localDaemonWindowTransferRefused(err error) bool {
	var wire appwire.WireError
	return errors.As(err, &wire) && wire.Code == appwire.CodeInvalidParams
}

// localDaemonWindowTransferResume names the intra-turn continuation a bounded
// transfer page advertises through a partial turn fragment. A reopened turn's
// items can surround another turn's, so the partial turn is not always the
// page's first (or last): every fragment is considered, and the resume position
// is that fragment's own open end. A page cut at a turn boundary returns nil.
func localDaemonWindowTransferResume(page appwire.ThreadReadResponse, backward bool) *appwire.ThreadWindowTransfer {
	if backward {
		for _, turn := range page.Thread.Turns {
			if !turn.HasEarlierItems || len(turn.Items) == 0 || turn.Items[0].Position == nil {
				continue
			}
			return &appwire.ThreadWindowTransfer{TurnID: turn.ID, Position: *turn.Items[0].Position, Before: true}
		}
		return nil
	}
	for _, turn := range slices.Backward(page.Thread.Turns) {
		if !turn.HasLaterItems || len(turn.Items) == 0 {
			continue
		}
		last := turn.Items[len(turn.Items)-1]
		if last.Position == nil {
			continue
		}
		return &appwire.ThreadWindowTransfer{TurnID: turn.ID, Position: *last.Position}
	}
	return nil
}

// localDaemonMergeWindowTurns unions a page's positioned items into the walk's
// accumulated turns in transcript order. Turns, not pages, are not the physical
// unit here: a reopened turn can have items on both sides of another turn, so
// two pages fetched by turn selector can interleave. Appending or prepending
// would then duplicate a position or place a later fragment before an earlier
// one, which the packer's strictly-increasing candidate order rejects. The
// merge keys every item by position, keeps one delivery of each, regroups
// adjacent turn runs, and leaves a turn open on an end only while the union
// still lacks items a page reported missing there.
func localDaemonMergeWindowTurns(accumulated, page []appwire.Turn, prepend bool) ([]appwire.Turn, error) {
	accumulatedCandidates, err := appitempaging.CandidatesFromTurns(accumulated)
	if err != nil {
		return nil, err
	}
	pageCandidates, err := appitempaging.CandidatesFromTurns(page)
	if err != nil {
		return nil, err
	}
	byPosition := make(map[appwire.ThreadItemPosition]appitempaging.TranscriptItemCandidate, len(accumulatedCandidates)+len(pageCandidates))
	for _, candidate := range pageCandidates {
		byPosition[candidate.Position] = candidate
	}
	for _, candidate := range accumulatedCandidates {
		byPosition[candidate.Position] = candidate
	}
	merged := make([]appitempaging.TranscriptItemCandidate, 0, len(byPosition))
	for _, candidate := range byPosition {
		merged = append(merged, candidate)
	}
	slices.SortFunc(merged, func(a, b appitempaging.TranscriptItemCandidate) int {
		return appitempaging.ComparePosition(a.Position, b.Position)
	})
	turns, err := appitempaging.RegroupTurnFragments(merged)
	if err != nil {
		return nil, err
	}
	openEarlier, openLater := localDaemonTransferOpenEnds(accumulated, page)
	for index := range turns {
		turns[index].HasEarlierItems = false
		turns[index].HasLaterItems = false
	}
	for turnID, boundary := range openEarlier {
		if localDaemonTransferCovers(merged, turnID, boundary, false) {
			continue
		}
		for index := range turns {
			if turns[index].ID == turnID {
				turns[index].HasEarlierItems = true
				break
			}
		}
	}
	for turnID, boundary := range openLater {
		if localDaemonTransferCovers(merged, turnID, boundary, true) {
			continue
		}
		for index := len(turns) - 1; index >= 0; index-- {
			if turns[index].ID == turnID {
				turns[index].HasLaterItems = true
				break
			}
		}
	}
	return localDaemonInsertEmptyWindowShells(turns, accumulated, page, prepend), nil
}

// localDaemonTransferOpenEnds records, per turn, the boundary position a page
// reported missing items beyond: earlier than an earlier-items fragment's first
// item, later than a later-items fragment's last item.
func localDaemonTransferOpenEnds(accumulated, page []appwire.Turn) (map[string]appwire.ThreadItemPosition, map[string]appwire.ThreadItemPosition) {
	earlier := make(map[string]appwire.ThreadItemPosition)
	later := make(map[string]appwire.ThreadItemPosition)
	record := func(turns []appwire.Turn) {
		for _, turn := range turns {
			if turn.ID == "" || len(turn.Items) == 0 {
				continue
			}
			first, last := turn.Items[0], turn.Items[len(turn.Items)-1]
			if turn.HasEarlierItems && first.Position != nil {
				current, seen := earlier[turn.ID]
				if !seen || appitempaging.ComparePosition(*first.Position, current) < 0 {
					earlier[turn.ID] = *first.Position
				}
			}
			if turn.HasLaterItems && last.Position != nil {
				current, seen := later[turn.ID]
				if !seen || appitempaging.ComparePosition(*last.Position, current) > 0 {
					later[turn.ID] = *last.Position
				}
			}
		}
	}
	record(accumulated)
	record(page)
	return earlier, later
}

// localDaemonTransferCovers reports whether the union already holds an item of
// the turn beyond the boundary a page reported open: older for an earlier-items
// end, newer for a later-items end.
func localDaemonTransferCovers(merged []appitempaging.TranscriptItemCandidate, turnID string, boundary appwire.ThreadItemPosition, newer bool) bool {
	for _, candidate := range merged {
		if candidate.TurnID != turnID {
			continue
		}
		order := appitempaging.ComparePosition(candidate.Position, boundary)
		if (newer && order > 0) || (!newer && order < 0) {
			return true
		}
	}
	return false
}

// localDaemonInsertEmptyWindowShells restores the shells of selected turns that
// projected no items. Regrouping drops them, but the packer needs the shell to
// keep the turn in the window. Shells follow the pages' turn order.
func localDaemonInsertEmptyWindowShells(turns, accumulated, page []appwire.Turn, prepend bool) []appwire.Turn {
	order := make([]string, 0, len(accumulated)+len(page))
	seen := make(map[string]bool, len(accumulated)+len(page))
	appendOrder := func(list []appwire.Turn) {
		for _, turn := range list {
			if turn.ID == "" || seen[turn.ID] {
				continue
			}
			seen[turn.ID] = true
			order = append(order, turn.ID)
		}
	}
	if prepend {
		appendOrder(page)
		appendOrder(accumulated)
	} else {
		appendOrder(accumulated)
		appendOrder(page)
	}
	rank := make(map[string]int, len(order))
	for index, id := range order {
		rank[id] = index
	}
	shells := make(map[string]appwire.Turn)
	collect := func(list []appwire.Turn) {
		for _, turn := range list {
			if turn.ID == "" || len(turn.Items) != 0 {
				continue
			}
			if _, exists := shells[turn.ID]; !exists {
				shells[turn.ID] = turn
			}
		}
	}
	collect(accumulated)
	collect(page)
	present := make(map[string]bool, len(turns))
	for _, turn := range turns {
		present[turn.ID] = true
	}
	merged := append([]appwire.Turn(nil), turns...)
	for id, shell := range shells {
		if present[id] {
			continue
		}
		at := len(merged)
		for index, turn := range merged {
			if turnRank, ok := rank[turn.ID]; ok && turnRank > rank[id] {
				at = index
				break
			}
		}
		merged = append(merged, appwire.Turn{})
		copy(merged[at+1:], merged[at:])
		merged[at] = shell
	}
	return merged
}

// localDaemonSourceIncarnation removes the normalized window fence a daemon
// applies to a windowed read's snapshot. Each transfer page names a different
// window selector, so its fence differs even when both pages project the same
// source transcript; the unfenced value is the identity that must be compared.
func localDaemonSourceIncarnation(incarnation string) string {
	if source, ok := appwire.ThreadWindowSourceIncarnation(incarnation); ok {
		return source
	}
	return incarnation
}

// localDaemonNextWindowPage names the daemon read that fetches the turns the
// page withheld. A since window continues strictly after its logical newest
// served turn; a latest or before window continues strictly before its logical
// oldest served turn. The boundary comes from the page's window result because
// a reopened turn's fragments interleave with the turns around it: the page's
// physical last (or first) fragment need not belong to the turn the next
// selector must resume from, and a selector that names an already-served turn
// spends its limit on that turn instead of the withheld one.
func localDaemonNextWindowPage(selector appwire.ThreadTurnWindow, page appwire.ThreadReadResponse) (appwire.ThreadTurnWindow, bool) {
	if page.Window == nil || page.Window.WithheldTurns <= 0 || len(page.Thread.Turns) == 0 {
		return appwire.ThreadTurnWindow{}, false
	}
	limit := page.Window.WithheldTurns
	if selector.Since != "" {
		newest := page.Window.LastServedTurnID
		if newest == "" {
			newest = page.Thread.Turns[len(page.Thread.Turns)-1].ID
		}
		if newest == "" {
			return appwire.ThreadTurnWindow{}, false
		}
		return appwire.ThreadTurnWindow{Since: newest, Limit: limit}, true
	}
	oldest := page.Window.FirstServedTurnID
	if oldest == "" {
		oldest = page.Thread.Turns[0].ID
	}
	if oldest == "" {
		return appwire.ThreadTurnWindow{}, false
	}
	return appwire.ThreadTurnWindow{Before: &appwire.ThreadTurnBoundary{TurnID: oldest, Limit: limit}}, true
}

func localDaemonWindowTransferTarget(requested int) int {
	switch {
	case requested <= 0:
		return localDaemonWindowTransferBudgetDefault
	case requested < localDaemonWindowTransferBudgetFloor:
		return localDaemonWindowTransferBudgetFloor
	case requested > localDaemonWindowTransferBudgetMax:
		return localDaemonWindowTransferBudgetMax
	default:
		return requested
	}
}

// localDaemonWindowSelectedBytes estimates the transcript content a page holds
// after the requested type filter and per-item byte bounds, which is what the
// packer measures. It deliberately omits the envelope and metadata the packer
// adds, so it never overstates what the packer can serve.
func localDaemonWindowSelectedBytes(turns []appwire.Turn, params appwire.ThreadWindowParams) int {
	previewBytes := params.PreviewBytes
	if previewBytes == 0 {
		previewBytes = 2 << 10
	}
	messageBytes := params.MessageBytes
	if messageBytes == 0 {
		messageBytes = 8 << 10
	}
	total := 0
	for _, turn := range turns {
		for _, item := range turn.Items {
			if !localDaemonWindowIncludesItem(params.ItemTypes, item) {
				continue
			}
			size := len(item.Text) + len(item.Delta) + len(item.ArgumentsJSON) + len(item.Description) + len(item.Output) + len(item.Error) + len(item.Raw)
			if (item.Type == "agentMessage" || item.Type == "userMessage") && len(item.Text) > messageBytes {
				size -= len(item.Text) - messageBytes
			}
			if len(item.Output) > previewBytes {
				size -= len(item.Output) - previewBytes
			}
			total += size
		}
	}
	return total
}

// localDaemonWindowIncludesItem mirrors the packer's item type predicate,
// including the source-aware "messages" alias, because the source decides how
// far to walk a transfer page before the packer sees it.
func localDaemonWindowIncludesItem(itemTypes []string, item appwire.ThreadItem) bool {
	if len(itemTypes) == 0 {
		return true
	}
	for _, itemType := range itemTypes {
		if itemType == item.Type {
			return true
		}
		if itemType != "messages" {
			continue
		}
		switch item.Type {
		case "agentMessage", "userMessage":
			return true
		case "steering":
			if item.Source == "user" {
				return true
			}
		}
	}
	return false
}

// ReadThreadAtEntry reads an exact daemon endpoint, including before roster
// admission, within the source's recovery cancellation scope.
func (s *LocalDaemonSource) ReadThreadAtEntry(ctx context.Context, entry rendezvous.Entry, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	var out appwire.ThreadReadResponse
	err := s.withClient(ctx, entry, func(ctx context.Context, client *appwire.Client) error {
		if outlineUnsupportedForPeer(client.Features(), params.ItemsView) {
			return appwire.OutlineUnsupported()
		}
		params.ItemLimit = clampLegacyItemLimit(client.Features(), params.ItemLimit)
		var callErr error
		out, callErr = client.ThreadRead(ctx, params)
		if callErr == nil {
			supported := client.Features().SessionTools
			out.TargetSessionToolsSupported = &supported
		}
		return callErr
	})
	return out, err
}

// RetireDaemonAtEntry forwards a safe-retire request to an exact daemon
// endpoint within the source's recovery cancellation scope. The hub has
// already validated this exact entry (and released its locks: the daemon can
// hold the request while its session namer settles); the params — including the
// rendered ownership identity — pass through verbatim, and the daemon's
// answer (fresh blocker refusal or accepted claim) passes back untransformed.
func (s *LocalDaemonSource) RetireDaemonAtEntry(ctx context.Context, entry rendezvous.Entry, params appwire.DaemonRetireParams) (appwire.DaemonRetireResponse, error) {
	var out appwire.DaemonRetireResponse
	err := s.withClient(ctx, entry, func(ctx context.Context, client *appwire.Client) error {
		var callErr error
		out, callErr = client.DaemonRetire(ctx, params)
		return callErr
	})
	return out, err
}

// SetDaemonIdleTimeoutAtEntry forwards an idle-deadline change to an exact
// daemon endpoint within the source's recovery cancellation scope. The hub has
// already resolved this entry from its roster; the params — including the
// rendered ownership identity — pass through verbatim, as do the daemon's
// answer and errors.
func (s *LocalDaemonSource) SetDaemonIdleTimeoutAtEntry(ctx context.Context, entry rendezvous.Entry, params appwire.DaemonIdleTimeoutSetParams) (appwire.DaemonIdleTimeoutSetResponse, error) {
	var out appwire.DaemonIdleTimeoutSetResponse
	err := s.withClient(ctx, entry, func(ctx context.Context, client *appwire.Client) error {
		var callErr error
		out, callErr = client.DaemonIdleTimeoutSet(ctx, params)
		return callErr
	})
	return out, err
}

func (s *LocalDaemonSource) ListTurns(ctx context.Context, params appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
	entry, err := s.entryForReadRef(params.Ref, params.ThreadID)
	if err != nil {
		return appwire.ThreadTurnsListResponse{}, err
	}
	var out appwire.ThreadTurnsListResponse
	err = s.withClient(ctx, entry, func(ctx context.Context, client *appwire.Client) error {
		if outlineUnsupportedForPeer(client.Features(), params.ItemsView) {
			return appwire.OutlineUnsupported()
		}
		params.ItemLimit = clampLegacyItemLimit(client.Features(), params.ItemLimit)
		var callErr error
		out, callErr = client.ThreadTurnsList(ctx, params)
		return callErr
	})
	return out, err
}

// FetchHistoryItems hydrates full items at transcript positions on the
// daemon's versioned history method. There is no legacy fallback: a daemon
// without HistoryOutlineV1 is refused so the caller leaves the row collapsed
// rather than guessing at the item.
func (s *LocalDaemonSource) FetchHistoryItems(ctx context.Context, params appwire.ThreadHistoryItemsFetchParams) (appwire.ThreadHistoryItemsFetchResponse, error) {
	if err := appwire.ValidateThreadHistoryItemsFetchParams(params); err != nil {
		return appwire.ThreadHistoryItemsFetchResponse{}, err
	}
	entry, err := s.entryForReadRef(params.Ref, params.ThreadID)
	if err != nil {
		return appwire.ThreadHistoryItemsFetchResponse{}, err
	}
	var out appwire.ThreadHistoryItemsFetchResponse
	err = s.withClient(ctx, entry, func(ctx context.Context, client *appwire.Client) error {
		if !client.Features().HistoryOutlineV1 {
			return appwire.OutlineUnsupported()
		}
		var callErr error
		out, callErr = client.ThreadHistoryItemsFetch(ctx, params)
		return callErr
	})
	return out, err
}

func (s *LocalDaemonSource) StartThread(context.Context, appwire.ThreadStartParams) (appwire.ThreadStartResponse, error) {
	return appwire.ThreadStartResponse{}, appwire.Unavailable("local daemon source cannot start threads directly")
}

func (s *LocalDaemonSource) ResumeThread(context.Context, appwire.ThreadResumeParams) (appwire.ThreadResumeResponse, error) {
	return appwire.ThreadResumeResponse{}, appwire.Unavailable("local daemon source cannot resume threads directly")
}

func (s *LocalDaemonSource) ForkThread(context.Context, appwire.ThreadForkParams) (appwire.ThreadForkResponse, error) {
	return appwire.ThreadForkResponse{}, appwire.Unavailable("local daemon source cannot fork threads directly")
}

func (s *LocalDaemonSource) StartTurn(ctx context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
	entry, err := s.entryForRef(params.Ref, params.ThreadID)
	if err != nil {
		return appwire.TurnStartResponse{}, err
	}
	return s.StartTurnAtEntry(ctx, entry, params)
}

// StartTurnAtEntry sends input to an exact daemon within shared recovery cancellation.
func (s *LocalDaemonSource) StartTurnAtEntry(ctx context.Context, entry rendezvous.Entry, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
	var out appwire.TurnStartResponse
	err := s.withMutationClient(ctx, entry, params.ClientMutationID, func(ctx context.Context, client *appwire.Client) error {
		proof, err := s.targetManagerProof(ctx, entry, params.ManagerProof)
		if err != nil {
			return err
		}
		params.ManagerProof = proof
		if err := gateSkillInputOnClient(ctx, client, params.Ref, params.ThreadID, params.Input); err != nil {
			return err
		}
		var callErr error
		out, callErr = client.TurnStart(ctx, params)
		return callErr
	})
	return out, err
}

func (s *LocalDaemonSource) SteerTurn(ctx context.Context, params appwire.TurnSteerParams) (appwire.TurnSteerResponse, error) {
	entry, err := s.entryForRef(params.Ref, params.ThreadID)
	if err != nil {
		return appwire.TurnSteerResponse{}, localDaemonMutationEntryError(params.ClientMutationID, err)
	}
	var out appwire.TurnSteerResponse
	err = s.withMutationClient(ctx, entry, params.ClientMutationID, func(ctx context.Context, client *appwire.Client) error {
		proof, err := s.targetManagerProof(ctx, entry, params.ManagerProof)
		if err != nil {
			return err
		}
		params.ManagerProof = proof
		if err := gateSkillInputOnClient(ctx, client, params.Ref, params.ThreadID, params.Input); err != nil {
			return err
		}
		return client.Request(ctx, appwire.MethodTurnSteer, params, &out)
	})
	return out, err
}

func (s *LocalDaemonSource) ResolveSandboxEscalation(ctx context.Context, params appwire.SandboxEscalationResolveParams) error {
	entry, err := s.entryForRef(params.Ref, params.ThreadID)
	if err != nil {
		return err
	}
	return s.withClient(ctx, entry, func(ctx context.Context, client *appwire.Client) error {
		proof, err := s.targetManagerProof(ctx, entry, params.ManagerProof)
		if err != nil {
			return err
		}
		params.ManagerProof = proof
		return client.Request(ctx, appwire.MethodEvenerSandboxEscalationResolve, params, nil)
	})
}

// targetManagerProof binds a hub-authorized caller label to the live target
// runtime. A missing binding must fail closed, never turn Manager input human.
func (s *LocalDaemonSource) targetManagerProof(ctx context.Context, entry rendezvous.Entry, proof *appwire.SessionActorProof) (*appwire.SessionActorProof, error) {
	if proof == nil {
		return nil, nil
	}
	if err := s.ensureSessionToolsBinding(ctx, entry); err != nil {
		return nil, err
	}
	ref := localDaemonWorkspaceRef(s.sourceID, entry, entry.SessionID)
	s.sessionToolsMu.Lock()
	connection, ok := s.sessionToolsConnections[ref]
	s.sessionToolsMu.Unlock()
	if !ok || connection.binding.BindingID == "" || connection.binding.InstanceID != entry.SessionID {
		return nil, appwire.InvalidRequest("Manager target has no live binding")
	}
	bound := *proof
	bound.BindingID = connection.binding.BindingID
	return &bound, nil
}

// ensureSessionToolsBinding establishes the target's canonical relay binding
// under the caller's context when Manager input races RunSessionTools's
// background setup: a newly discovered or resumed worker can receive input
// before the retained relay finishes binding. The canonical relay's dial
// installs the binding, and a retention read through the shared session
// performs or awaits that dial, so the input waits for the same setup
// instead of being refused by it. Failures surface as themselves: an
// unreachable daemon is a retryable dial error, not a missing binding.
//
// A cached binding only vouches while the relay connection that published it
// is still connected: the daemon cancels the binding when that connection
// closes, and the cache keeps the old BindingID until the re-dial replaces
// it. Input sent on the canceled binding is refused with no recovery, so a
// stale epoch falls through to the acquisition below, which awaits the
// re-dial and the replacement binding under the caller's context.
func (s *LocalDaemonSource) ensureSessionToolsBinding(ctx context.Context, entry rendezvous.Entry) error {
	if s.sessionToolsFactory == nil {
		return nil
	}
	raw := localDaemonWorkspaceRef(s.sourceID, entry, entry.SessionID)
	ref, err := appwire.ParseRef(raw)
	if err != nil {
		return err
	}
	s.sessionToolsMu.Lock()
	connection, ok := s.sessionToolsConnections[raw]
	valid := ok && connection.binding.BindingID != "" && connection.binding.InstanceID == entry.SessionID
	s.sessionToolsMu.Unlock()
	if valid {
		s.relayMu.Lock()
		session := s.relaySessions[raw]
		s.relayMu.Unlock()
		if session != nil && session.connectionEpochLive(connection.epoch) {
			return nil
		}
	}
	lease, err := s.AcquireRelaySession(ref)
	if err != nil {
		return err
	}
	defer lease.Close()
	read, err := lease.Read(ctx, appwire.ThreadReadParams{Ref: raw})
	if err != nil {
		return err
	}
	if read.Handoff != nil {
		read.Handoff.Prepare()
		read.Handoff.Commit()
	}
	return nil
}

// StopDelegate forwards evener/delegate/stop to the root's daemon. Like every
// root mutation it targets the root's own entry, never a subagent's alias.
func (s *LocalDaemonSource) StopDelegate(ctx context.Context, params appwire.DelegateStopParams) (appwire.DelegateStopResponse, error) {
	entry, err := s.entryForRef(params.Ref, params.ThreadID)
	if err != nil {
		return appwire.DelegateStopResponse{}, err
	}
	var out appwire.DelegateStopResponse
	err = s.withClient(ctx, entry, func(ctx context.Context, client *appwire.Client) error {
		return client.Request(ctx, appwire.MethodEvenerDelegateStop, params, &out)
	})
	return out, err
}

// MutationStatus asks the live daemon that routes this ref which of the named
// mutations it already settled. It reads only; a missing route is the caller's
// signal to fall back to the session's persisted journal.
func (s *LocalDaemonSource) MutationStatus(ctx context.Context, params appwire.MutationStatusParams) (appwire.MutationStatusResponse, error) {
	entry, err := s.entryForRef(params.Ref, params.ThreadID)
	if err != nil {
		return appwire.MutationStatusResponse{}, err
	}
	var out appwire.MutationStatusResponse
	err = s.withClient(ctx, entry, func(ctx context.Context, client *appwire.Client) error {
		return client.Request(ctx, appwire.MethodEvenerMutationStatus, params, &out)
	})
	return out, err
}

func (s *LocalDaemonSource) StopJob(ctx context.Context, request appwire.SessionStopRequest) (appwire.SessionStopResponse, error) {
	ref := ""
	if request.Job != nil {
		ref = request.Job.Ref
	} else if request.OwnedDelegate != nil {
		ref = request.OwnedDelegate.Ref
	}
	entry, err := s.entryForRef(ref, "")
	if err != nil {
		return appwire.SessionStopResponse{}, err
	}
	var out appwire.SessionStopResponse
	err = s.withClient(ctx, entry, func(ctx context.Context, client *appwire.Client) error {
		return client.Request(ctx, appwire.MethodEvenerJobsStop, request, &out)
	})
	return out, err
}

func (s *LocalDaemonSource) InterruptTurn(ctx context.Context, params appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
	entry, err := s.entryForRef(params.Ref, params.ThreadID)
	if err != nil {
		return appwire.TurnInterruptResponse{}, localDaemonMutationEntryError(params.ClientMutationID, err)
	}
	var out appwire.TurnInterruptResponse
	err = s.withMutationClient(ctx, entry, params.ClientMutationID, func(ctx context.Context, client *appwire.Client) error {
		return client.Request(ctx, appwire.MethodTurnInterrupt, params, &out)
	})
	return out, err
}

func (s *LocalDaemonSource) QueueTurn(ctx context.Context, params appwire.TurnQueueParams) (appwire.TurnQueueResponse, error) {
	entry, err := s.entryForRef(params.Ref, "")
	if err != nil {
		return appwire.TurnQueueResponse{}, localDaemonMutationEntryError(params.ClientMutationID, err)
	}
	var out appwire.TurnQueueResponse
	err = s.withMutationClient(ctx, entry, params.ClientMutationID, func(ctx context.Context, client *appwire.Client) error {
		proof, err := s.targetManagerProof(ctx, entry, params.ManagerProof)
		if err != nil {
			return err
		}
		params.ManagerProof = proof
		if err := gateSkillInputOnClient(ctx, client, params.Ref, "", params.Input); err != nil {
			return err
		}
		return client.Request(ctx, appwire.MethodTurnQueue, params, &out)
	})
	return out, err
}

func (s *LocalDaemonSource) DrainAsSteer(ctx context.Context, params appwire.TurnDrainAsSteerParams) (appwire.TurnDrainAsSteerResponse, error) {
	entry, err := s.entryForRef(params.Ref, "")
	if err != nil {
		return appwire.TurnDrainAsSteerResponse{}, localDaemonMutationEntryError(params.ClientMutationID, err)
	}
	var out appwire.TurnDrainAsSteerResponse
	err = s.withMutationClient(ctx, entry, params.ClientMutationID, func(ctx context.Context, client *appwire.Client) error {
		proof, err := s.targetManagerProof(ctx, entry, params.ManagerProof)
		if err != nil {
			return err
		}
		params.ManagerProof = proof
		if err := gateSkillInputOnClient(ctx, client, params.Ref, "", params.Input); err != nil {
			return err
		}
		return client.Request(ctx, appwire.MethodTurnDrainAsSteer, params, &out)
	})
	return out, err
}

func (s *LocalDaemonSource) PromoteQueuedAsSteer(ctx context.Context, params appwire.TurnPromoteQueuedAsSteerParams) (appwire.TurnPromoteQueuedAsSteerResponse, error) {
	entry, err := s.entryForRef(params.Ref, "")
	if err != nil {
		return appwire.TurnPromoteQueuedAsSteerResponse{}, localDaemonMutationEntryError(params.ClientMutationID, err)
	}
	var out appwire.TurnPromoteQueuedAsSteerResponse
	err = s.withMutationClient(ctx, entry, params.ClientMutationID, func(ctx context.Context, client *appwire.Client) error {
		proof, err := s.targetManagerProof(ctx, entry, params.ManagerProof)
		if err != nil {
			return err
		}
		params.ManagerProof = proof
		return client.Request(ctx, appwire.MethodTurnPromoteQueuedAsSteer, params, &out)
	})
	return out, err
}

func (s *LocalDaemonSource) CancelQueued(ctx context.Context, params appwire.TurnCancelQueuedParams) (appwire.TurnCancelQueuedResponse, error) {
	return localForwardMutation(ctx, s, params.Ref, params.ClientMutationID, func(ctx context.Context, client *appwire.Client) (appwire.TurnCancelQueuedResponse, error) {
		return client.TurnCancelQueued(ctx, params)
	})
}

func (s *LocalDaemonSource) CompactThread(ctx context.Context, params appwire.ThreadCompactStartParams) error {
	return localForwardVoid(ctx, s, params.Ref, func(ctx context.Context, client *appwire.Client) error {
		return client.ThreadCompactStart(ctx, params)
	})
}

func (s *LocalDaemonSource) ShutdownThread(ctx context.Context, params appwire.ThreadShutdownParams) error {
	return localForwardVoid(ctx, s, params.Ref, func(ctx context.Context, client *appwire.Client) error {
		return client.ThreadShutdown(ctx, params)
	})
}

func (s *LocalDaemonSource) SetThreadModel(ctx context.Context, params appwire.ThreadModelSetParams) error {
	return localForwardVoid(ctx, s, params.Ref, func(ctx context.Context, client *appwire.Client) error {
		return client.ThreadModelSet(ctx, params)
	})
}

func (s *LocalDaemonSource) SetThreadVisionModel(ctx context.Context, params appwire.ThreadVisionModelSetParams) error {
	return localForwardVoid(ctx, s, params.Ref, func(ctx context.Context, client *appwire.Client) error {
		return client.ThreadVisionModelSet(ctx, params)
	})
}

func (s *LocalDaemonSource) SetThreadReasoningEffort(ctx context.Context, params appwire.ThreadReasoningEffortSetParams) error {
	return localForwardVoid(ctx, s, params.Ref, func(ctx context.Context, client *appwire.Client) error {
		return client.ThreadReasoningEffortSet(ctx, params)
	})
}

func (s *LocalDaemonSource) SetThreadName(ctx context.Context, params appwire.ThreadNameSetParams) error {
	return localForwardVoid(ctx, s, params.Ref, func(ctx context.Context, client *appwire.Client) error {
		return client.ThreadNameSet(ctx, params)
	})
}

func (s *LocalDaemonSource) GoalSet(ctx context.Context, params appwire.GoalSetParams) (appwire.GoalSetResponse, error) {
	return localForward(ctx, s, params.Ref, func(ctx context.Context, client *appwire.Client) (appwire.GoalSetResponse, error) {
		return client.GoalSet(ctx, params)
	})
}

func (s *LocalDaemonSource) NotesHumanSet(ctx context.Context, params appwire.NotesHumanSetParams) (appwire.NotesHumanSetResponse, error) {
	return localForwardMutation(ctx, s, params.Ref, params.ClientMutationID, func(ctx context.Context, client *appwire.Client) (appwire.NotesHumanSetResponse, error) {
		return requestAs[appwire.NotesHumanSetResponse](ctx, client, appwire.MethodNotesHumanSet, params)
	})
}

func (s *LocalDaemonSource) UrlsRemove(ctx context.Context, params appwire.UrlsRemoveParams) (appwire.UrlsRemoveResponse, error) {
	return localForwardMutation(ctx, s, params.Ref, params.ClientMutationID, func(ctx context.Context, client *appwire.Client) (appwire.UrlsRemoveResponse, error) {
		return requestAs[appwire.UrlsRemoveResponse](ctx, client, appwire.MethodUrlsRemove, params)
	})
}

func (s *LocalDaemonSource) ClearThread(ctx context.Context, params appwire.ThreadClearParams) (appwire.ThreadClearResponse, error) {
	return localForward(ctx, s, params.Ref, func(ctx context.Context, client *appwire.Client) (appwire.ThreadClearResponse, error) {
		return client.ThreadClear(ctx, params)
	})
}

func (s *LocalDaemonSource) ListModels(ctx context.Context, params appwire.ModelListParams) (appwire.ModelListResponse, error) {
	entries := s.liveEntries()
	if len(entries) == 0 {
		return appwire.ModelListResponse{}, nil
	}
	var out appwire.ModelListResponse
	err := s.withClient(ctx, localDaemonRendezvousEntry(entries[0]), func(ctx context.Context, client *appwire.Client) error {
		var callErr error
		out, callErr = client.ModelList(ctx, params)
		return callErr
	})
	return out, err
}

func (s *LocalDaemonSource) ListTasks(ctx context.Context, params appwire.TaskListParams) (appwire.TaskListResponse, error) {
	return localForward(ctx, s, params.Ref, func(ctx context.Context, client *appwire.Client) (appwire.TaskListResponse, error) {
		return client.TasksList(ctx, params)
	})
}

func (s *LocalDaemonSource) ListJobs(ctx context.Context, params appwire.JobsListParams) (appwire.JobsListResponse, error) {
	return localForward(ctx, s, params.Ref, func(ctx context.Context, client *appwire.Client) (appwire.JobsListResponse, error) {
		return client.JobsList(ctx, params)
	})
}

func (s *LocalDaemonSource) JobOutput(ctx context.Context, params appwire.JobsOutputParams) (appwire.JobsOutputResponse, error) {
	return localForward(ctx, s, params.Ref, func(ctx context.Context, client *appwire.Client) (appwire.JobsOutputResponse, error) {
		return client.JobOutput(ctx, params)
	})
}

func (s *LocalDaemonSource) JobGet(ctx context.Context, params appwire.JobsGetParams) (appwire.JobsGetResponse, error) {
	return localForward(ctx, s, params.Ref, func(ctx context.Context, client *appwire.Client) (appwire.JobsGetResponse, error) {
		return client.JobsGet(ctx, params)
	})
}

func (s *LocalDaemonSource) SubscribeThread(ctx context.Context, params appwire.ThreadReadParams) (<-chan appwire.Notification, error) {
	key := relaySessionKey(s.sourceID, params.Ref, params.ThreadID)
	s.relayMu.Lock()
	pending := s.legacyRelays[key]
	delete(s.legacyRelays, key)
	s.relayMu.Unlock()
	if pending.stop != nil {
		pending.stop()
	}

	lease := pending.lease
	handoff := pending.handoff
	var err error
	if lease == nil {
		lease, err = s.acquireRelaySession(params)
		if err != nil {
			return nil, err
		}
		// This operation's whole contract is to subscribe, so its read
		// carries the demand itself: the originating consumer read may
		// reach here with Subscribe false (a relayOnThreadRead history
		// read), and the relay no longer forces the field.
		params.Subscribe = true
		result, readErr := lease.Read(ctx, params)
		if readErr != nil {
			lease.Close()
			return nil, readErr
		}
		handoff = result.Handoff
	}
	deliveries, err := lease.Listen(ctx)
	if err != nil {
		handoff.Abort()
		lease.Close()
		return nil, err
	}
	handoff.Commit()
	out := make(chan appwire.Notification, 128)
	go func() {
		defer close(out)
		defer lease.Close()
		for {
			select {
			case <-ctx.Done():
				return
			case delivery, ok := <-deliveries:
				if !ok {
					return
				}
				forwardLocalDaemonNotification(ctx, out, delivery.Notification)
				delivery.Acknowledge()
			}
		}
	}()
	return out, nil
}

func relaySessionKey(sourceID, rawRef, threadID string) string {
	if ref, err := appwire.ParseRef(rawRef); err == nil {
		return ref.String()
	}
	return appwire.Ref{SourceID: sourceID, ThreadID: threadID}.String()
}

func forwardLocalDaemonNotification(ctx context.Context, out chan<- appwire.Notification, notification appwire.Notification) {
	select {
	case <-ctx.Done():
	case out <- notification:
	}
}

// localForwardVoid sends one non-mutation RPC for the session params.Ref names
// to that session's daemon.
func localForwardVoid(ctx context.Context, s *LocalDaemonSource, ref string, call func(context.Context, *appwire.Client) error) error {
	entry, err := s.entryForRef(ref, "")
	if err != nil {
		return err
	}
	return s.withClient(ctx, entry, call)
}

// localForward is localForwardVoid for an RPC that returns a result.
func localForward[R any](ctx context.Context, s *LocalDaemonSource, ref string, call func(context.Context, *appwire.Client) (R, error)) (R, error) {
	var out R
	err := localForwardVoid(ctx, s, ref, func(ctx context.Context, client *appwire.Client) error {
		var callErr error
		out, callErr = call(ctx, client)
		return callErr
	})
	return out, err
}

// localForwardMutation sends one mutation to the daemon for ref. A lost
// response, or a session that has gone away, is reported against
// clientMutationID so the caller knows whether the mutation was accepted.
func localForwardMutation[R any](ctx context.Context, s *LocalDaemonSource, ref, clientMutationID string, call func(context.Context, *appwire.Client) (R, error)) (R, error) {
	var out R
	entry, err := s.entryForRef(ref, "")
	if err != nil {
		return out, localDaemonMutationEntryError(clientMutationID, err)
	}
	err = s.withMutationClient(ctx, entry, clientMutationID, func(ctx context.Context, client *appwire.Client) error {
		var callErr error
		out, callErr = call(ctx, client)
		return callErr
	})
	return out, err
}

// requestAs sends a method that has no typed client helper and decodes its result.
func requestAs[R any](ctx context.Context, client *appwire.Client, method string, params any) (R, error) {
	var out R
	err := client.Request(ctx, method, params, &out)
	return out, err
}

func (s *LocalDaemonSource) withClient(ctx context.Context, entry rendezvous.Entry, fn func(context.Context, *appwire.Client) error) error {
	return s.withClientCallMapper(ctx, entry, fn, localDaemonCallError)
}

func (s *LocalDaemonSource) withMutationClient(
	ctx context.Context,
	entry rendezvous.Entry,
	clientMutationID string,
	fn func(context.Context, *appwire.Client) error,
) error {
	return s.withClientCallMapper(ctx, entry, fn, func(err error) error {
		return localDaemonMutationCallError(clientMutationID, err)
	})
}

// hasSkillInputItem reports whether an input carries a canonical skill
// selection, the condition under which a forwarded mutation must first prove
// the target advertises skill input support.
func hasSkillInputItem(items []appwire.InputItem) bool {
	for _, item := range items {
		if item.Type == "skill" || item.Type == "command" {
			return true
		}
	}
	return false
}

func hasFileInputItem(items []appwire.InputItem) bool {
	for _, item := range items {
		if item.Type == "file" {
			return true
		}
	}
	return false
}

// gateSkillInputOnClient enforces the target daemon's SkillInput capability on
// the same connection as the mutation being forwarded: the capability read and
// the mutation cannot be split across endpoints, so a daemon restart between
// them cannot let a selection reach a target that never advertised it. The
// read carries no subscription and no turns — only the capability verdict.
// A read failure is a rejection, never permission: a target whose capability
// cannot be read is treated exactly like one that does not support skill
// input, and an older daemon's absent capability reads false the same way.
func gateSkillInputOnClient(ctx context.Context, client *appwire.Client, ref, threadID string, input []appwire.InputItem) error {
	if !hasSkillInputItem(input) && !hasFileInputItem(input) {
		return nil
	}
	response, err := client.ThreadRead(ctx, appwire.ThreadReadParams{
		Ref:          ref,
		ThreadID:     threadID,
		Subscribe:    false,
		IncludeTurns: false,
	})
	if err != nil {
		return err
	}
	if err := appwire.ValidateSkillInputSupport(input, response.Thread.Evener.Capabilities.SkillInput); err != nil {
		return appwire.InvalidParams(err.Error())
	}
	if err := appwire.ValidateCommandInputSupport(input, response.Thread.Evener.Capabilities.CommandInput); err != nil {
		return appwire.InvalidParams(err.Error())
	}
	if err := appwire.ValidateFileInputSupport(input, response.Thread.Evener.Capabilities.FileInput); err != nil {
		return appwire.InvalidParams(err.Error())
	}
	return nil
}

func (s *LocalDaemonSource) withClientCallMapper(
	ctx context.Context,
	entry rendezvous.Entry,
	fn func(context.Context, *appwire.Client) error,
	mapCallError func(error) error,
) error {
	ctx, finish := s.beginDaemonCall(ctx, entry)
	defer finish()
	if err := ctx.Err(); err != nil {
		return err
	}
	transport, err := s.dialDaemon(ctx, entry)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return localDaemonDialError(err)
	}
	defer transport.Close() //nolint:errcheck // transport cleanup; error is not actionable
	client := appwire.NewClient(transport)
	client.SetLogger(hubLog)
	client.Start(ctx)
	if err := initializeDaemonClient(ctx, client, appwire.Capabilities{}); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := fn(ctx, client); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return mapCallError(err)
	}
	return nil
}

// localDaemonDialError maps transport-level failures observed during the
// websocket dial or Initialize handshake to a SessionUnavailable wire error,
// so the hub's auto-resume gate can fire. It does NOT map application-level
// JSON-RPC error responses (which retain semantic meaning) or caller context
// cancellation (which the call site checks separately).
func localDaemonDialError(err error) error {
	if err == nil {
		return nil
	}

	// The shared transport-loss shapes, plus a websocket close during the
	// handshake: the daemon answered the HTTP upgrade but the connection died
	// before Initialize completed.
	if _, closed := errors.AsType[websocket.CloseError](err); closed || isTransportLoss(err) {
		return appwire.RetryableSessionUnavailable("local daemon unavailable: " + err.Error())
	}
	return err
}

func localDaemonCallError(err error) error {
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return localDaemonDialError(err)
	}
	if wire.Code != appwire.CodeInternalError {
		return err
	}
	// Only a failure the client synthesized because its read loop is gone is a
	// transport failure; the client marks it with TransportFailureError. An
	// InternalError that arrived intact is the daemon's own application verdict
	// and is preserved. Guessing from message text reclassified errors such as
	// "cannot parse transcript: unexpected EOF" (or, with a bare "eof"
	// substring, "eoffice validation failed") as response loss and drove an
	// automatic mutation retry for a failure that was never a transport loss.
	if !appwire.IsTransportFailure(err) {
		return err
	}
	return appwire.RetryableSessionUnavailable("local daemon unavailable: " + wire.Message)
}

func localDaemonMutationCallError(clientMutationID string, err error) error {
	// A delivered WireError is an application verdict regardless of its data
	// shape. Retain that provenance before mapping a transport failure to an
	// ordinary SessionUnavailable WireError.
	if _, delivered := errors.AsType[appwire.WireError](err); delivered && !appwire.IsTransportFailure(err) {
		return err
	}
	mapped := localDaemonCallError(err)
	wire, ok := errors.AsType[appwire.WireError](mapped)
	if !ok || wire.Code != appwire.CodeUnavailable {
		return mapped
	}
	return mutationOutcomeUnknown("mutation outcome is unknown after local daemon response loss", clientMutationID, appwire.RetryDispositionAutomatic)
}

func localDaemonMutationEntryError(clientMutationID string, err error) error {
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		return err
	}
	data, ok := wire.Data.(appwire.ErrorData)
	if wire.Code != appwire.CodeUnavailable || !ok || data.EvenerErrorInfo != appwire.ErrorSessionUnavailable {
		return err
	}
	return wire.NotAccepted(clientMutationID)
}

// DaemonInitializeError identifies failures before a daemon accepts session RPCs.
// Its underlying wire error remains available for protocol error reporting.
type DaemonInitializeError struct {
	Err error
}

func (e DaemonInitializeError) Error() string { return e.Err.Error() }
func (e DaemonInitializeError) Unwrap() error { return e.Err }

func localDaemonInitializeError(err error) error {
	mapped := localDaemonCallError(err)
	// localDaemonCallError already classifies a WireError: an intact
	// InternalError is the daemon's application verdict and a synthesized
	// transport failure is SessionUnavailable. Only a non-wire result — a raw
	// dial or connect error — still needs the dial fallback, so a delivered
	// InternalError can never be reclassified by its message text here.
	if _, ok := errors.AsType[appwire.WireError](mapped); ok {
		return DaemonInitializeError{Err: mapped}
	}
	return DaemonInitializeError{Err: localDaemonDialError(mapped)}
}

// dialDaemon is the only path that presents a roster credential to a local
// daemon endpoint. It verifies the endpoint is loopback and, for an entry
// that carries process identity, that the process the entry names still owns
// it, before the credential leaves the hub.
func (s *LocalDaemonSource) dialDaemon(ctx context.Context, entry rendezvous.Entry) (appwire.Transport, error) {
	if err := s.verifyDaemonPeer(entry); err != nil {
		return nil, err
	}
	return s.dial(ctx, entry.Endpoint, s.client, daemonAuthHeader(entry.HubToken))
}

func (s *LocalDaemonSource) verifyDaemonPeer(entry rendezvous.Entry) error {
	if !loopbackDaemonEndpoint(entry.Endpoint) {
		return DaemonInitializeError{Err: appwire.RetryableSessionUnavailable("local daemon endpoint is not loopback; restart evener serve with a loopback --addr")}
	}
	identify := s.identifyEntry
	if identify == nil {
		identify = daemonprocess.IdentifyEntry
	}
	identityEntry := daemonProcessIdentityEntry(entry)
	if !daemonEntryIdentityKnown(identityEntry) {
		// No legacy fallback: an entry that cannot name its process is not
		// dialed. A fresh daemon spawn writes a complete entry; until then
		// the session is unavailable and a restart is required.
		return DaemonInitializeError{Err: appwire.SessionUnavailable("local daemon entry lacks process identity; restart the daemon")}
	}
	// The verifier is consulted only after the entry carries the metadata
	// it needs, so a substitute cannot bypass the metadata requirement.
	if identify(identityEntry) != daemonprocess.IdentityOwner {
		return DaemonInitializeError{Err: appwire.RetryableSessionUnavailable("local daemon endpoint is not owned by the roster entry's process")}
	}
	return nil
}

// loopbackDaemonEndpoint reports whether endpoint names this host's loopback
// interface. A daemon writes its own listener address into the roster, so
// anything else is not a local daemon.
func loopbackDaemonEndpoint(endpoint string) bool {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || httpguard.LoopbackAuthority(u.Host) != u.Host)
}

// daemonProcessIdentityEntry resolves the session whose process and API log
// the entry names. An in-process child alias carries the child's session ID
// for routing, but the daemon process owns the root's log, so verification
// uses the entry's instance identity.
func daemonProcessIdentityEntry(entry rendezvous.Entry) rendezvous.Entry {
	if instanceID := strings.TrimSpace(entry.InstanceID); instanceID != "" {
		entry.SessionID = instanceID
		entry.ThreadID = instanceID
	}
	return entry
}

// daemonEntryIdentityKnown reports whether entry carries the fields the
// process verifier needs. Current daemons always write them; a legacy entry
// without them is refused rather than dialed.
func daemonEntryIdentityKnown(entry rendezvous.Entry) bool {
	if entry.PID <= 0 || entry.StartedAt.IsZero() || strings.TrimSpace(entry.StateDir) == "" {
		return false
	}
	sessionID := entry.SessionID
	if sessionID == "" {
		sessionID = entry.ThreadID
	}
	return sessionID != "" && sessionID != "." && sessionID != ".." && !strings.ContainsAny(sessionID, "/\\\x00")
}

// initializeDaemonClient runs the AppWire initialize handshake with a local
// daemon and rejects evener-hub peers so a stale rendezvous entry whose freed
// loopback port was later bound by a hub cannot self-dial into a relay deadlock.
func initializeDaemonClient(ctx context.Context, client *appwire.Client, capabilities appwire.Capabilities) error {
	resp, err := client.Initialize(ctx, appwire.InitializeParams{
		ClientInfo:   appwire.ClientInfo{Name: "evener-hub"},
		Capabilities: capabilities,
	})
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return localDaemonInitializeError(err)
	}
	if strings.TrimSpace(resp.ServerInfo.Name) == "evener-hub" {
		return DaemonInitializeError{
			Err: appwire.RetryableSessionUnavailable("local daemon endpoint answered as hub"),
		}
	}
	return nil
}

func localDaemonSubscribeReadError(err error) error {
	mapped := localDaemonCallError(err)
	if _, ok := errors.AsType[appwire.WireError](mapped); ok {
		return mapped
	}
	return localDaemonDialError(mapped)
}

func daemonAuthHeader(token string) http.Header {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil
	}
	header := http.Header{}
	header.Set("Authorization", "Bearer "+token)
	return header
}

func (s *LocalDaemonSource) entryForRef(rawRef, threadID string) (rendezvous.Entry, error) {
	return s.entryForRefMode(rawRef, threadID, false)
}

func (s *LocalDaemonSource) entryForReadRef(rawRef, threadID string) (rendezvous.Entry, error) {
	return s.entryForRefMode(rawRef, threadID, true)
}

func (s *LocalDaemonSource) entryForRefMode(rawRef, threadID string, allowReadOnlyAlias bool) (rendezvous.Entry, error) {
	item, err := s.localEntryForRefMode(rawRef, threadID, allowReadOnlyAlias)
	if err != nil {
		return rendezvous.Entry{}, err
	}
	return localDaemonRendezvousEntry(item), nil
}

func (s *LocalDaemonSource) localEntryForRefMode(rawRef, threadID string, allowReadOnlyAlias bool) (LocalDaemonEntry, error) {
	requestedRef := strings.TrimSpace(rawRef)
	if requestedRef != "" {
		ref, err := appwire.ParseRef(requestedRef)
		if err != nil {
			return LocalDaemonEntry{}, err
		}
		if ref.SourceID != s.sourceID {
			return LocalDaemonEntry{}, fmt.Errorf("%w: %s", ErrSourceNotFound, ref.SourceID)
		}
		threadID = ref.ThreadID
	}
	for _, item := range s.liveEntries() {
		if item.ReadOnlyAlias && !allowReadOnlyAlias {
			continue
		}
		if s.localEntryNamesRef(item, requestedRef, threadID) {
			return item, nil
		}
	}
	return LocalDaemonEntry{}, appwire.SessionUnavailable("thread not found: " + threadID)
}

// localEntryNamesRef reports whether an entry is the one a ref (or, without a
// ref, a thread id) addresses: by its workspace ref, its thread id or its
// session id.
func (s *LocalDaemonSource) localEntryNamesRef(item LocalDaemonEntry, requestedRef, threadID string) bool {
	entry := localDaemonRendezvousEntry(item)
	if requestedRef != "" && localDaemonWorkspaceRef(s.sourceID, entry, localDaemonThreadID(item)) == requestedRef {
		return true
	}
	return localDaemonThreadID(item) == threadID || entry.SessionID == threadID
}

func (s *LocalDaemonSource) liveEntries() []LocalDaemonEntry {
	entries := s.listedEntries()
	out := make([]LocalDaemonEntry, 0, len(entries))
	for _, item := range entries {
		if localDaemonEntryRouteEligible(item, true) && item.Entry.Protocol == appwire.ProtocolVersion && item.Status != appwire.ThreadStatusRestartRequired {
			out = append(out, item)
		}
	}
	return out
}

func localDaemonEntryRouteEligible(item LocalDaemonEntry, allowReadOnlyAlias bool) bool {
	return !item.Crashed && (allowReadOnlyAlias || !item.ReadOnlyAlias)
}

// listedEntries preserves confirmed incompatible owners for display, without
// admitting them to the live RPC routes selected by liveEntries.
func (s *LocalDaemonSource) listedEntries() []LocalDaemonEntry {
	if s.entries == nil {
		return nil
	}
	entries := s.entries()
	out := make([]LocalDaemonEntry, 0, len(entries))
	for _, item := range entries {
		entry := item.Entry
		if entry.Endpoint == "" || localDaemonThreadID(item) == "" || (entry.Protocol != appwire.ProtocolVersion && item.Status != appwire.ThreadStatusRestartRequired && !item.Crashed) {
			continue
		}
		sourceID := entry.SourceID
		if sourceID == "" {
			sourceID = s.sourceID
		}
		if sourceID != s.sourceID {
			continue
		}
		out = append(out, item)
	}
	return out
}

func (s *LocalDaemonSource) threadFromEntry(item LocalDaemonEntry) appwire.Thread {
	return s.threadFromEntryAt(item, time.Time{})
}

func (s *LocalDaemonSource) threadFromEntryAt(item LocalDaemonEntry, builtAt time.Time) appwire.Thread {
	entry := localDaemonRendezvousEntry(item)
	threadID := localDaemonThreadID(item)
	ref := localDaemonWorkspaceRef(s.sourceID, entry, threadID)
	instanceID := firstLocalNonEmpty(entry.InstanceID, threadID)
	status := localDaemonThreadStatus(item.Status)
	if item.Crashed {
		status = appwire.ThreadStatusSystemError
		item.ActiveTurnID = ""
		item.ActiveTurnStartedAt = 0
		item.Activity = nil
	}
	startedAt := int64(0)
	if !entry.StartedAt.IsZero() {
		startedAt = entry.StartedAt.Unix()
	}
	thread := appwire.Thread{
		ID:            threadID,
		SessionID:     entry.SessionID,
		Preview:       entry.SessionID,
		ModelProvider: firstLocalNonEmpty(item.CurrentModel, entry.Model, entry.Provider),
		CreatedAt:     startedAt,
		UpdatedAt:     startedAt,
		CWD:           entry.WorkingDir,
		Path:          filepath.Base(entry.WorkingDir),
		Source:        s.sourceID,
		Evener: appwire.EvenerThread{
			Ref:                 ref,
			InstanceID:          instanceID,
			ActiveTurnID:        item.ActiveTurnID,
			ActiveTurnStartedAt: item.ActiveTurnStartedAt,
			QuietForMS:          FleetQuietForMS(status == appwire.ThreadStatusActive, item.Subagents.Running, item.Activity, builtAt),
			ProbeState:          item.ProbeState,
			Crashed:             item.Crashed,
			Manager:             item.Manager,
			Capabilities:        listRowCapabilities(item, status),
			AskPending:          item.PendingAsk,
			AwaitingAnswer:      item.AwaitingAnswer,
			PendingQuestion:     appwire.ClonePendingQuestion(item.PendingQuestion),
			PendingAsk:          appwire.ClonePendingAsk(item.PendingAskState),
			Failure:             appwire.CloneThreadFailure(item.Failure),
			PendingEscalations:  append([]appwire.SandboxEscalationRequested(nil), item.PendingEscalations...),
			LastTurnEndedAt:     item.LastTurnEndedAt,
			LastMessage:         item.LastMessage,
			Tasks:               appwire.CloneTaskAggregate(item.Tasks),
		},
		Status: appwire.ThreadStatus{Type: status},
	}
	if status == appwire.ThreadStatusActive && item.ProbeState == appwire.ThreadProbeStateFresh && item.PendingEscalation {
		thread.Status.ActiveFlags = []string{appwire.ThreadActiveFlagWaitingOnApproval}
	}
	if tally := item.Subagents; tally != (appwire.SubagentTally{}) {
		thread.Evener.Subagents = &tally
	}
	if status == appwire.ThreadStatusRestartRequired {
		// A restart-required session cannot act, but its saved notes and its
		// saved transcript (the hub pages it from a before position itself) are
		// still readable: advertise the read capabilities alone and let the write gate
		// (and the daemon's admission fence) refuse every mutation. The alias
		// guard is redundant with the alias gate below, which clears every
		// capability; it is here so this advertisement never depends on that
		// branch running after it.
		thread.Evener.Capabilities = appwire.ThreadCapabilities{SharedNotes: !item.ReadOnlyAlias, PageBefore: !item.ReadOnlyAlias}
	}
	if item.ReadOnlyAlias {
		// A read-only descendant alias still carries its own live watches: they
		// are read-only row state, not a mutation surface, so the alias guard
		// that suppresses the jobs block does not apply to them. A child with no
		// watches gets no diagnostics block at all.
		if len(item.Watches) > 0 {
			thread.Evener.Diagnostics = &appwire.EvenerDiagnostics{
				Watches: cloneLocalDaemonWatches(item.Watches),
			}
		}
	} else if len(item.RunningJobs) > 0 || len(item.CompletedJobs) > 0 || len(item.Watches) > 0 {
		jobs := make([]appwire.EvenerJobInfo, 0, len(item.RunningJobs)+len(item.CompletedJobs))
		jobs = append(jobs, item.RunningJobs...)
		jobs = append(jobs, item.CompletedJobs...)
		thread.Evener.Diagnostics = &appwire.EvenerDiagnostics{
			Jobs:    cloneLocalDaemonJobs(jobs),
			Watches: cloneLocalDaemonWatches(item.Watches),
		}
	}
	if item.ReadOnlyAlias {
		thread.Evener.Ref = appwire.Ref{SourceID: s.sourceID, ThreadID: threadID}.String()
		thread.Evener.Capabilities = appwire.ThreadCapabilities{}
		thread.Evener.Kind = "subagent"
		if item.OwnerSessionID != "" {
			thread.Evener.ParentRef = localDaemonWorkspaceRef(s.sourceID, item.Entry, item.OwnerSessionID)
		}
	}
	return thread
}

type threadListBuiltAtContextKey struct{}

// WithThreadListBuiltAt gives every local discovery row the response's one
// sampled build moment. Other list callers omit fleet quiet time.
func WithThreadListBuiltAt(ctx context.Context, builtAt time.Time) context.Context {
	return context.WithValue(ctx, threadListBuiltAtContextKey{}, builtAt)
}

func threadListBuiltAt(ctx context.Context) time.Time {
	builtAt, _ := ctx.Value(threadListBuiltAtContextKey{}).(time.Time)
	return builtAt
}

// FleetQuietForMS applies the roster activity meter's quiet-time rule at one
// caller-owned moment. A retained or absent activity sample supplies nil.
func FleetQuietForMS(working bool, runningSubagents int, activity *appwire.ThreadActivity, builtAt time.Time) *int64 {
	if !working || runningSubagents != 0 || activity == nil || builtAt.IsZero() {
		return nil
	}
	quiet := max(builtAt.Sub(time.UnixMilli(activity.LastActivityAt)).Milliseconds(), 0)
	return &quiet
}

// listRowCapabilities projects a local list row's capability set. A probed
// row mirrors the daemon's own answer — the same set a ThreadRead of the
// session serves, cut from the same probe as the row's status — so the same
// session cannot read differently from ListThreads and from ThreadRead
// (#1840). Fork is no exception: the daemon hardwires its bit false, and
// the hub's applyHubForkCapability is the single owner that turns it on,
// on every path that serves a local row.
//
// The hand literal below is the fallback for rows no probe answered: it
// approximates the daemon's expected answer at the row's status, folding
// what the daemon folds (appCapabilitiesLocked) rather than overstating a
// session until a read hydrates it. The restart-required and read-only
// alias branches in threadFromEntry still replace the whole set after this
// projection.
func listRowCapabilities(item LocalDaemonEntry, status string) appwire.ThreadCapabilities {
	if item.CapabilitiesKnown {
		return item.Capabilities
	}
	// Spell the daemon's own status gates once, positive, the way
	// appCapabilitiesLocked does.
	active := status == appwire.ThreadStatusActive
	closed := status == appwire.ThreadStatusClosed
	return appwire.ThreadCapabilities{
		// The daemon refuses a plain send while a turn runs and once the
		// session is closed; a session awaiting a user answer keeps it.
		Send: !active && !closed,
		// Steer, Interrupt and Queue advertise harness support and are
		// withheld the way the daemon withholds them: closed removes all
		// three (appCapabilitiesLocked's `!closed`), while `active` moves
		// none of them (#1363, #1375). Gating only Queue left a closed
		// entry advertising two actions the daemon it mirrors refuses.
		Steer:     !closed,
		Interrupt: !closed,
		Compact:   !closed,
		// Clear is the one !closed bit that also folds activity — the daemon
		// gates it on !active for the same reason as Send — and folds
		// unresolved approval work (clearBlockedReasonLocked): the roster
		// carries the ask and escalation flags, so an unprobed row withholds
		// Clear while either is pending. Queued work stays beyond the
		// roster's view, the approximation's honest limit.
		Clear:       !item.ReadOnlyAlias && !active && !closed && !item.PendingAsk && !item.PendingEscalation,
		Shutdown:    true,
		ChangeModel: !closed,
		// The daemon advertises this whenever its vision-model seam is wired
		// (every current daemon wires it at startup) and withholds it when
		// closed, like its siblings here; the live-hub probe showed list rows
		// understating it while the same session's read advertised it, the
		// same drift class SkillInput had.
		ChangeVisionModel: !closed,
		// Folding `active` into Queue made ListThreads disagree with
		// ThreadRead and the status frames for the same session.
		Queue:       !item.ReadOnlyAlias && !closed,
		Goal:        !closed,
		SharedNotes: !item.ReadOnlyAlias && !closed,
		Rename:      !closed,
		// SkillInput follows the harness-support rule Steer, Interrupt
		// and Queue follow (#1375, #1840): every current daemon wires all
		// four input-bearing turn mutations, so a live local session's
		// list row must not understate it until a read hydrates. It is
		// deliberately not closed-gated, because the daemon's own
		// advertisement is not either (appCapabilitiesLocked's
		// skillInputSupportedLocked) — the actions that could carry a
		// selection are the ones `!closed` withholds. The hub's mutation
		// gates re-verify against the live daemon, so a daemon that
		// genuinely lacks the support still refuses each selection
		// honestly.
		SkillInput:   true,
		CommandInput: true,
		// Open sessions get the subagent stop, the way Interrupt gates on
		// !closed. A descendant alias never does: the stop targets the root
		// that owns the tree.
		StopSubagent: !item.ReadOnlyAlias && !closed,
	}
}

func cloneLocalDaemonJobs(in []appwire.EvenerJobInfo) []appwire.EvenerJobInfo {
	return appwire.CloneEvenerJobs(in)
}

func cloneLocalDaemonWatches(in []appwire.EvenerWatchInfo) []appwire.EvenerWatchInfo {
	return appwire.CloneEvenerWatches(in)
}

func localDaemonRendezvousEntry(item LocalDaemonEntry) rendezvous.Entry {
	entry := item.Entry
	if item.SessionID != "" {
		entry.SessionID = item.SessionID
	}
	if item.ReadOnlyAlias && strings.TrimSpace(entry.InstanceID) == "" {
		// A legacy root entry may predate instance identity; the alias still
		// names its owner, which is the process the dial must verify.
		entry.InstanceID = item.OwnerSessionID
	}
	return entry
}

func localDaemonWorkspaceRef(sourceID string, entry rendezvous.Entry, threadID string) string {
	return LocalDaemonWorkspaceRef(sourceID, entry, threadID)
}

// LocalDaemonWorkspaceRef is the shared roster/discovery workspace identity.
// An explicit workspace survives Clear. Without one, the reference uses the
// projected thread ID.
func LocalDaemonWorkspaceRef(sourceID string, entry rendezvous.Entry, threadID string) string {
	if ref, err := appwire.ParseRef(strings.TrimSpace(entry.WorkspaceRef)); err == nil && ref.SourceID == sourceID {
		return ref.String()
	}
	return appwire.Ref{SourceID: sourceID, ThreadID: threadID}.String()
}

func localDaemonItemDaemonIdentity(entry rendezvous.Entry) string {
	instanceID := strings.TrimSpace(entry.InstanceID)
	if instanceID == "" {
		instanceID = strings.TrimSpace(entry.SessionID)
	}
	return fmt.Sprintf("instance=%s;pid=%d;started=%s;endpoint=%s", instanceID, entry.PID, entry.StartedAt.UTC().String(), strings.TrimSpace(entry.Endpoint))
}

func localDaemonThreadID(item LocalDaemonEntry) string {
	if item.SessionID != "" {
		return item.SessionID
	}
	return firstLocalNonEmpty(item.Entry.ThreadID, item.Entry.SessionID)
}

func localDaemonThreadStatus(status string) string {
	switch strings.TrimSpace(status) {
	case appwire.ThreadStatusActive:
		return appwire.ThreadStatusActive
	case appwire.ThreadStatusAwaiting:
		return appwire.ThreadStatusAwaiting
	case appwire.ThreadStatusWarning:
		return appwire.ThreadStatusWarning
	case appwire.ThreadStatusSystemError:
		return appwire.ThreadStatusSystemError
	case appwire.ThreadStatusClosed:
		return appwire.ThreadStatusClosed
	case appwire.ThreadStatusNotLoaded:
		return appwire.ThreadStatusNotLoaded
	case appwire.ThreadStatusRestartRequired:
		return appwire.ThreadStatusRestartRequired
	case appwire.ThreadStatusIdle:
		return appwire.ThreadStatusIdle
	default:
		return appwire.ThreadStatusIdle
	}
}

func localThreadLess(a, b appwire.Thread) bool {
	au, bu := localThreadUpdatedAt(a), localThreadUpdatedAt(b)
	if au != bu {
		return au > bu
	}
	ac, bc := localThreadCreatedAt(a), localThreadCreatedAt(b)
	if ac != bc {
		return ac > bc
	}
	if cmp := compareLocalOrderText(localThreadTitle(a), localThreadTitle(b)); cmp != 0 {
		return cmp < 0
	}
	return compareLocalOrderText(firstLocalNonEmpty(a.ID, a.SessionID), firstLocalNonEmpty(b.ID, b.SessionID)) < 0
}

// localThreadCompare is the three-way form of localThreadLess for
// slices.SortFunc.
func localThreadCompare(a, b appwire.Thread) int {
	if localThreadLess(a, b) {
		return -1
	}
	if localThreadLess(b, a) {
		return 1
	}
	return 0
}

func localThreadUpdatedAt(thread appwire.Thread) int64 {
	if thread.UpdatedAt > 0 {
		return thread.UpdatedAt
	}
	if thread.CreatedAt > 0 {
		return thread.CreatedAt
	}
	return 0
}

func localThreadCreatedAt(thread appwire.Thread) int64 {
	if thread.CreatedAt > 0 {
		return thread.CreatedAt
	}
	if thread.UpdatedAt > 0 {
		return thread.UpdatedAt
	}
	return 0
}

func localThreadTitle(thread appwire.Thread) string {
	return firstLocalNonEmpty(thread.Name, thread.Preview, thread.SessionID, thread.ID)
}

func compareLocalOrderText(a, b string) int {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	af := strings.ToLower(a)
	bf := strings.ToLower(b)
	if af < bf {
		return -1
	}
	if af > bf {
		return 1
	}
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func firstLocalNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
