package appsource

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/sshconn"
	"primeradiant.com/evener/internal/appitempaging"
)

// RemoteHubClientFunc returns an attached, initialized AppWire client for the
// named remote host, attaching on first use. Component 04 supplies it. A
// production RemoteHubSource resolves its calls through the attached-only
// lookup instead (SetHostClientIfAttached, backed by Manager.ClientIfAttached),
// so this dialing connector is the fallback for tests and one of the explicit
// attach triggers the hub itself drives (`hubcore.WebConfig.RemoteHostClient`).
type RemoteHubClientFunc func(ctx context.Context, host string) (*appwire.Client, error)

// RemoteHubSource exposes a remote evener hub as one more appsource.Source on
// the controller hub. Its ID is the host name from the controller's [[hosts]]
// config; every call is forwarded to the remote hub's AppWire edge over a
// single long-lived client, and every ref is translated between the
// controller's "<host>:<thread>" namespace and the remote hub's
// "local:<thread>" namespace.
//
// This is components 05a-05d: the read path (ID, ListThreads, ReadThread,
// ListTurns, ListModels, and the item-mode paging seam) plus registration,
// subscription fan-out, and the turn/thread lifecycle mutations (including
// mutation-unknown mapping) that live in remote_hub_mutations.go.
//
// The client is never cached here: every request re-invokes the connector, so a
// component-04 reconnect that swaps the underlying client is picked up
// automatically.
type RemoteHubSource struct {
	id string
	// roots is the host's configured [[hosts]].roots scoping. It is retained
	// for the staged 05b/05c/05d lifecycle, mutation and capability work, which
	// is the "advisory inputs to components 04/05" contract in
	// hubcore.HostConfig; the 05a read path does not narrow by root.
	roots  []string
	client RemoteHubClientFunc
	// clientIfAttached is the non-dialing, attached-only client lookup
	// (SetHostClientIfAttached, backed by sshconn.Manager.ClientIfAttached). Every
	// call the source serves resolves through it, so a direct read, mutation,
	// subscription, or probe can never implicitly attach a dormant host or re-dial
	// one that dropped. It is nil only in tests, where the wired RemoteHubClientFunc
	// stays the fallback; production always installs it.
	clientIfAttached func(host string) (*appwire.Client, bool)

	// itemPaging retains the opaque remote item cursor behind the
	// controller-owned cursor minted for it, mirroring the bounded local-daemon
	// snapshot: an evicted continuation degrades to a typed stale-cursor error
	// instead of leaking the remote hub's cursor identity into the controller.
	itemPaging remoteItemPagingCache

	// itemPagingLocks serializes the peek → remote I/O → put read-modify-write
	// for one remote thread, mirroring LocalDaemonSource.itemPagingLocks. Without
	// it, concurrent requests for the same thread interleave: one request's
	// RebaseCursor can be applied to another request's retained remote cursor and
	// replay a stale boundary under a newer incarnation. The key is the
	// controller-side ref, the same key the paging cache uses.
	itemPagingLocks keyedMutexRegistry
	subMu           sync.Mutex
	subs            map[string]*remoteHubSubscription // key: remote thread ID
	drains          map[*appwire.Client]struct{}      // clients whose notification stream is being drained
	// remoteMu serializes the wire-level subscribe and unsubscribe a
	// subscription's lifecycle emits against the routing-table mutation that
	// decides them, so a replacement's subscribe can never land before its
	// predecessor's unsubscribe for the same remote thread. subMu is always
	// taken inside it, never the other way around.
	remoteMu sync.Mutex
	// online is the optional availability signal: it reports whether the
	// remote host currently has a live channel. nil means online (the pre-06
	// default); the setter is called once at registration.
	online func() bool

	// hostSubs are host-level (non-thread) notification consumers registered
	// through SubscribeHostNotifications, e.g. the component-07a remote-admin
	// fan-out. They are fed by the same drainLoop that routes thread
	// notifications, never by a second reader of Client.Notifications().
	hostSubs map[*remoteHubHostSubscription]struct{}
	// hostFilter is the optional publish-time method filter for host-level
	// consumers: nil accepts every notification. It exists so a consumer can
	// exclude the noisy notification families it does not own before they reach
	// its bounded buffer. Guarded by subMu; installed once before serving.
	hostFilter func(method string) bool
	// hostNotifyDropped counts host-level notifications dropped because a
	// consumer's buffer was full. Host fan-out is deliberately non-blocking so a
	// stalled consumer cannot stall thread routing; this counter makes the
	// tradeoff observable.
	hostNotifyDropped atomic.Int64
}

var (
	_ Source                       = (*RemoteHubSource)(nil)
	_ ItemCandidateSource          = (*RemoteHubSource)(nil)
	_ ItemReadCandidateSource      = (*RemoteHubSource)(nil)
	_ ThreadStartIdempotencySource = (*RemoteHubSource)(nil)
)

func NewRemoteHubSource(id string, roots []string, client RemoteHubClientFunc) *RemoteHubSource {
	return &RemoteHubSource{
		id:       id,
		roots:    roots,
		client:   client,
		subs:     map[string]*remoteHubSubscription{},
		drains:   map[*appwire.Client]struct{}{},
		hostSubs: map[*remoteHubHostSubscription]struct{}{},
	}
}

func (s *RemoteHubSource) ID() string { return s.id }

// 05a staged two relay overrides here that 05b deletes: RelayOnThreadRead and
// SupportsThreadRelay both reported false only because SubscribeThread was
// notImplemented, and the hub's defaults (true for both) are the truth now. A
// thread/read — plain or subscribe:true — starts a controller relay, which
// attaches through SubscribeThread and retires that attach with its own
// thread/unsubscribe. See stripRemoteSubscription for why a read's own Subscribe
// flag still never reaches the wire on its own.

// EnrichThreadFileBackedImages reports that this source's threads name files on
// the remote host, not this one. The hub's file-backed output-image pass reads
// the thread's CWD on the local filesystem, so running it on a remote thread
// would probe controller-local paths named by remote data; the remote hub has
// already enriched its own replies.
func (s *RemoteHubSource) EnrichThreadFileBackedImages() bool { return false }

// SetHostClientIfAttached installs the non-dialing, attached-only client lookup
// (backed by sshconn.Manager.ClientIfAttached) that every call this source serves
// resolves through. It is expected to be called once at registration before the
// source serves; nil leaves the wired RemoteHubClientFunc as the fallback so
// tests that only inject a client function still work. With it installed a host
// that is not currently attached yields a typed SessionUnavailable error rather
// than a dial (component 05, §"Every other remote call is non-dialing").
func (s *RemoteHubSource) SetHostClientIfAttached(fn func(host string) (*appwire.Client, bool)) {
	s.clientIfAttached = fn
}

// SetHostOnline installs the availability signal: it reports whether the
// source's remote host currently has a live channel. It is optional and
// expected to be called once at registration before the source serves. With
// no signal installed the source reports online (the pre-06 default).
func (s *RemoteHubSource) SetHostOnline(fn func() bool) { s.online = fn }

// SetHostNotificationFilter installs the optional publish-time method filter
// for host-level notification consumers: only methods it accepts are published
// to them (nil accepts every notification). It is expected to be called once at
// registration before the source serves, like SetHostOnline.
func (s *RemoteHubSource) SetHostNotificationFilter(fn func(method string) bool) {
	s.subMu.Lock()
	s.hostFilter = fn
	s.subMu.Unlock()
}

// Online reports whether this source can currently serve requests.
func (s *RemoteHubSource) Online() bool {
	if s.online == nil {
		return true
	}
	return s.online()
}

// SessionToolsSupported reports whether the currently attached remote hub
// negotiated the SessionTools feature. A missing connection is unknown and is
// treated as unsupported by callers admitting observation watches.
func (s *RemoteHubSource) SessionToolsSupported(ctx context.Context) (supported, known bool) {
	client, err := s.resolveClient(ctx)
	if err != nil || client == nil {
		return false, false
	}
	return client.Features().SessionTools, true
}

// ThreadStartIdempotencySupportedIfAttached reports whether this source is
// online and its currently attached remote client negotiated
// FeatureSet.ThreadStartIdempotency, without dialing.
func (s *RemoteHubSource) ThreadStartIdempotencySupportedIfAttached() bool {
	if s == nil || !s.Online() || s.clientIfAttached == nil {
		return false
	}
	client, ok := s.clientIfAttached(s.id)
	return ok && client != nil && client.Features().ThreadStartIdempotency
}

// FileInputSupportedIfAttached reports whether this source is online and its
// currently attached remote hub negotiated FeatureSet.FileInput, without
// dialing. A missing connection is unknown and reads as unsupported, so
// thread/start rejects a file-bearing forward before it sends anything.
func (s *RemoteHubSource) FileInputSupportedIfAttached() bool {
	if s == nil || !s.Online() || s.clientIfAttached == nil {
		return false
	}
	client, ok := s.clientIfAttached(s.id)
	return ok && client != nil && client.Features().FileInput
}

// call forwards one request over the current remote client and translates any
// refs in the response back into the controller namespace. Errors bypass
// response translation; StartThread translates its createdRef error evidence
// separately, since an error has no response to translate.
//
// A caller cancellation or deadline stays raw at every step, exactly as
// mutationCall and LocalDaemonSource.withClientCallMapper leave ctx.Err(): the
// caller's own context ending is not host unavailability, so mapping it through
// would fire the auto-resume gate for a request the caller abandoned.
func (s *RemoteHubSource) call(ctx context.Context, method string, params any, out any) error {
	client, err := s.clientForCall(ctx)
	if err != nil {
		return err
	}
	return s.callOn(ctx, client, method, params, out)
}

// resolveClient returns the client to serve one call on. With the attached-only
// lookup installed (production) it answers from the host's live channel and
// reports a typed SessionUnavailable — never a dial — for a host that is not
// attached, so a direct read, mutation, subscription, or probe cannot implicitly
// attach a dormant host or re-dial one that dropped between a check and the call
// (component 05, §"Every other remote call is non-dialing"). With no lookup
// installed (tests) it falls back to the wired RemoteHubClientFunc.
//
// It is also the shared remote-dispatch seam the host-routing origin guard
// enforces (component 07, §"Host-routing origin guard"): every call the source
// serves — read, mutation, subscription, admin forward, or probe — resolves its
// client here, so a remote-originated request is refused typed before it can
// dispatch to any host. A request this hub serves from its own cached state
// never reaches this seam and is unaffected.
func (s *RemoteHubSource) resolveClient(ctx context.Context) (*appwire.Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := guardRemoteDispatch(ctx); err != nil {
		return nil, err
	}
	if s.clientIfAttached != nil {
		if client, ok := s.clientIfAttached(s.id); ok && client != nil {
			return client, nil
		}
		return nil, remoteHubUnavailable(s.id, "")
	}
	return s.client(ctx, s.id)
}

// callOn forwards one request on an already-resolved client and translates any
// refs in the response. Callers use it so every wire call of one operation
// runs on the exact client they resolved, not on whatever client the connector
// returns between calls.
func (s *RemoteHubSource) callOn(ctx context.Context, client *appwire.Client, method string, params any, out any) error {
	if err := ctx.Err(); err != nil {
		return s.mapCallError(err)
	}
	if err := s.requestOn(ctx, client, method, params, out); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return s.mapCallError(err)
	}
	return s.translateOut(client, out)
}

// clientForCall resolves the client for one wire operation. A versioned thread
// read or list resolves here before probing features so the probe and the
// request run on the same connection.
func (s *RemoteHubSource) clientForCall(ctx context.Context) (*appwire.Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	client, err := s.resolveClient(ctx)
	if err != nil {
		if callerErr := ctx.Err(); callerErr != nil {
			return nil, callerErr
		}
		return nil, s.mapConnectError(err)
	}
	return client, nil
}

type managerInputCallerKey struct{}

// WithManagerInputCaller marks work admitted by the local Manager's bound hub
// owner. Wire parameters cannot construct a Go context value.
func WithManagerInputCaller(ctx context.Context, callerRef string) context.Context {
	return context.WithValue(ctx, managerInputCallerKey{}, callerRef)
}

func (s *RemoteHubSource) requestOn(ctx context.Context, client *appwire.Client, method string, params any, out any) error {
	if caller, _ := ctx.Value(managerInputCallerKey{}).(string); caller != "" && (method == appwire.MethodTurnStart || method == appwire.MethodTurnQueue || method == appwire.MethodTurnSteer || method == appwire.MethodTurnDrainAsSteer || method == appwire.MethodTurnPromoteQueuedAsSteer || method == appwire.MethodEvenerSandboxEscalationResolve) {
		// The source translated the target ref first. The caller metadata came
		// from the bound hub owner and must never reach the ordinary human RPC.
		encoded, err := json.Marshal(params)
		if err != nil {
			return err
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &fields); err != nil {
			return err
		}
		delete(fields, "managerProof")
		encoded, err = json.Marshal(fields)
		if err != nil {
			return err
		}
		params = appwire.SessionToolsInput{CallerRef: caller, Method: method, Params: encoded}
		method = appwire.MethodHubSessionToolsInput
	}
	return client.Request(ctx, method, params, out)
}

// mapCallError mirrors LocalDaemonSource's error shapes for a remote hub: a
// transport-level failure (dial, EOF, reset, closed, timeout) becomes
// SessionUnavailable so the hub's auto-resume gate can fire, while an
// application-level WireError carrying a semantic code is preserved exactly.
// A caller cancellation or deadline is the caller's own context expiring, not
// host unavailability, so it stays raw exactly as localDaemonCallError leaves
// it.
func (s *RemoteHubSource) mapCallError(err error) error {
	if err == nil {
		return nil
	}
	// A legacy remote hub stamps `daemonless` on a failed saved-history read
	// whether or not a daemon still runs the thread: the
	// `unknown-owner`/live-identity split is newer than the peer. This
	// layer is the only one that knows the error was FORWARDED, so it is where
	// that ambiguity is made explicit - no protocol change, and every
	// downstream consumer gets an honest token instead of guessing.
	//
	// A legacy peer also cannot name an owner it never established, so a
	// `daemonless` stamp from a remote is `unknown-owner`: it says the read
	// failed, not that nobody serves the thread. Clearing a live hold on a
	// token that may lie loses a wait for its whole duration and emits no
	// update of its own to restore it, while preserving one that really ended
	// is corrected by the next successful read.
	//
	// Only the forwarded path normalizes. A local hub's own `daemonless` is
	// evidence it can stand behind: it asked the roster and got absence.
	err = appwire.NormalizeForwardedHistoryError(err)
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return s.transportUnavailable(err)
	}
	if wire.Code != appwire.CodeInternalError {
		return err
	}
	// Only a failure the client synthesized because its read loop is gone is a
	// transport failure; the client marks it with TransportFailureError. An
	// InternalError that arrived intact is the remote hub's own application
	// verdict and is preserved: reconstructing transport provenance from the
	// message text reclassified an intact "unexpected eof" as host
	// unavailability, which then became mutationOutcomeUnknown with an
	// automatic retry.
	if !appwire.IsTransportFailure(err) {
		return err
	}
	return remoteHubUnavailable(s.id, wire.Message)
}

// mapConnectError mirrors localDaemonDialError for the attach step: a timeout
// or reset while opening the SSH channel is host unavailability, not a slow
// request, so it is classified before the request-level mapping applies.
func (s *RemoteHubSource) mapConnectError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[appwire.WireError](err); ok {
		return s.mapCallError(err)
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	return s.transportUnavailable(err)
}

// MapAttachError classifies one attach/connect failure exactly as this source's
// own call and resolveClient path does. A caller that had to attach the host
// before calling this source — the explicit thread/list fan-out, which dials
// through the Ensure-backed RemoteHostClient and then lets the source's
// attached-only resolver serve the list — reports the failure through this so
// sshconn's transient attach failures (ErrSSHStart, ErrRestart) and transport
// losses reach it as the typed SessionUnavailable the auto-resume/refusal gates
// match, rather than as a raw transport error. The caller's own context ending
// stays raw, exactly as call leaves it.
func (s *RemoteHubSource) MapAttachError(err error) error {
	if err == nil {
		return nil
	}
	return s.mapConnectError(err)
}

// transportUnavailable maps a non-wire transport failure. Caller cancellation
// stays raw; every transport-shaped failure names the host so the fleet view
// and the auto-resume gate can attribute it.
//
// A write-side connection failure counts as transport loss, which is why
// isTransportLoss lists io.ErrClosedPipe, os.ErrClosed, net.ErrClosed, and
// appwire.ErrStreamClosed. The send path reports them when the stream's write
// side is already gone — a partial write onto a connection the peer has torn
// down, or the first write after this end closed it — and they are deliberately
// not distinguishable from the read-side failures around it: like io.EOF or
// EPIPE they say the connection failed mid-call, not that the request was never
// sent. All four shapes are needed because each layer reports its own: a pipe
// gives io.ErrClosedPipe, the SSH stdio path's closed descriptor gives
// os.ErrClosed ("file already closed", often wrapped in an *fs.PathError), a
// closed network connection gives net.ErrClosed, and the stream transport's
// closed or poisoned state gives appwire.ErrStreamClosed, which is the shape a
// host channel's teardown produces on the next write. For a forwarded read that
// is SessionUnavailable either way, and for a forwarded mutation
// remoteHubAdminMutationCallError re-labels exactly this unavailability to
// outcome-unknown/blocked, so a closed write cannot escape as a raw error a
// caller might blind-retry.
func (s *RemoteHubSource) transportUnavailable(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	// Component 04's attach step returns sshconn's typed start failure for a host
	// it could not reach or bring up (spawn, initialize, or preflight). That is
	// host unavailability, so it maps like any other transient transport failure.
	// sshconn.ErrSSHAuth, ErrProtocolIncompatible, ErrUnsupportedHost, and the
	// other terminal classes are deliberately not matched: they name a host that
	// will never attach and must stay raw so recovery is not retried forever.
	if errors.Is(err, sshconn.ErrSSHStart) {
		return remoteHubUnavailable(s.id, err.Error())
	}
	// A failed hub restart is transient as well: sshconn stays disconnected and
	// retries the restart on the next Ensure (ErrRestart is not terminal), so it
	// names a host that is momentarily down, not one that can never attach. A
	// recovery/auto-resume gate that saw the raw error could not attribute the
	// outage, so it maps like the other transient attach failures.
	if errors.Is(err, sshconn.ErrRestart) {
		return remoteHubUnavailable(s.id, err.Error())
	}
	if isTransportLoss(err) ||
		remoteHubTransportText(strings.ToLower(err.Error())) {
		return remoteHubUnavailable(s.id, err.Error())
	}
	return err
}

// remoteHubTransportText recognizes transport-shaped error text for the raw
// errors transportUnavailable still sees (it is no longer consulted for a
// WireError, whose provenance the client now carries). "eof" is matched as a
// standalone token only so a string that merely contains those letters is not
// reclassified as host unavailability.
func remoteHubTransportText(lower string) bool {
	switch {
	case isTransportLossText(lower),
		containsWord(lower, "eof"),
		strings.Contains(lower, "connection refused"),
		strings.Contains(lower, "closed pipe"),
		// os.ErrClosed's text: the descriptor this end writes to is gone, the
		// same class of failure as net.ErrClosed's "use of closed network
		// connection" below. transportUnavailable checks errors.Is(err,
		// os.ErrClosed) first, so this text fallback covers only the shapes a
		// transport library wraps without exposing the sentinel.
		strings.Contains(lower, "file already closed"):
		return true
	default:
		return false
	}
}

// containsWord reports whether text contains word delimited by non-word bytes.
func containsWord(text, word string) bool {
	for offset := 0; ; {
		index := strings.Index(text[offset:], word)
		if index < 0 {
			return false
		}
		index += offset
		end := index + len(word)
		if (index == 0 || !isWordByte(text[index-1])) && (end == len(text) || !isWordByte(text[end])) {
			return true
		}
		offset = index + 1
	}
}

func isWordByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_'
}

// remoteThreadListBudget is the deadline one controller-side ListThreads call
// runs under, in place of the local-daemon budget (app_threadlist.go).
//
// This source's list does NOT attach the host itself: ListThreads resolves its
// client through the attached-only lookup (clientIfAttached, backed by
// sshconn.Manager.ClientIfAttached) and never dials, so a direct read can never
// force a dormant host online or re-dial one that dropped. The attach that can
// precede the call is the explicit-SourceIDs trigger in the multi-source
// fan-out (app_threadlist.go), which dials through the Ensure-backed
// RemoteHostClient and then lets this source's attached-only resolver serve the
// list — both under the deadline the source reports. That attach is an ssh
// spawn, an AppWire initialize and a preflight (dial →
// hubcore.WebConfig.RemoteHostClient → sshconn.Manager.Ensure); the transport's
// own connect bound alone is 10s and the attach as a whole can run the
// restart/deploy ladder, so a three-second budget does not describe this call:
// it cuts a working attach off, and the timeout that results is
// indistinguishable from a broken host, because both are just "no threads". An
// unfiltered list then drops the whole host and reports success.
//
// This is what one list is worth waiting for: it covers the transport's 10s
// connect bound (sshconn's defaultConnectTimeout) plus the handshake with
// margin, so a host that cannot be reached fails on its own transport rather
// than on the list budget, and it stays far below the preflight and deploy
// bounds (sshconn's attemptLimit, 70s by default, and deployLimit, 10m) that no
// request may block on. An attach that outlives it is a sustained outage rather
// than a cold start, and that is the fleet's attachment state to report
// (component 06), not something a list may wait out.
const remoteThreadListBudget = 15 * time.Second

// ThreadListBudget reports the deadline ListThreads needs, over the fan-out's
// local-daemon default. See remoteThreadListBudget.
func (s *RemoteHubSource) ThreadListBudget() time.Duration { return remoteThreadListBudget }

// ThreadListSearches reports that ListThreads forwards SearchTerm and lets the
// owning hub apply it against the full prompt.
func (*RemoteHubSource) ThreadListSearches() bool { return true }

func (s *RemoteHubSource) ListThreads(ctx context.Context, params appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
	// The controller selected only other sources. remapRemoteSourceIDs would
	// drop every entry and forward a request with no filter at all, so an
	// explicit exclusion must never widen into an unfiltered list.
	if len(params.SourceIDs) > 0 && !slices.Contains(params.SourceIDs, s.id) {
		return appwire.ThreadListResponse{}, nil
	}
	remote := params
	// Only this hub's own namespace is representable in a controller ref, so an
	// unfiltered controller list is scoped to it: forwarding no filter lets a
	// nested remote hub return its own remote refs, which translateOut refuses
	// and which would otherwise abort the whole response.
	remote.SourceIDs = remapRemoteSourceIDs(s.id, params.SourceIDs)
	if len(remote.SourceIDs) == 0 {
		remote.SourceIDs = []string{remoteHubNamespace}
	}
	var out appwire.ThreadListResponse
	if err := s.call(ctx, appwire.MethodThreadList, remote, &out); err != nil {
		return appwire.ThreadListResponse{}, err
	}
	return out, nil
}

func (s *RemoteHubSource) ReadThread(ctx context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	ref, err := s.toRemoteRef(params.Ref, params.ThreadID)
	if err != nil {
		return appwire.ThreadReadResponse{}, err
	}
	client, err := s.clientForCall(ctx)
	if err != nil {
		return appwire.ThreadReadResponse{}, err
	}
	if outlineUnsupportedForPeer(client.Features(), params.ItemsView) {
		return appwire.ThreadReadResponse{}, appwire.OutlineUnsupported()
	}
	params.ItemLimit = clampLegacyItemLimit(client.Features(), params.ItemLimit)
	remote := params
	if strings.TrimSpace(params.Ref) == "" && strings.TrimSpace(params.ThreadID) != "" {
		// Bare-session lookup: omit Ref so the remote hub resolves the exact
		// session/past ID instead of matching a post-thread/clear replacement
		// daemon via its stable workspace Ref.
		remote.Ref = ""
	} else {
		remote.Ref = ref.String()
	}
	// Preserve the caller's ThreadID, empty included: the remote hub resolves a
	// bare non-empty ThreadID in preference to Ref, so sending the translated
	// ref's suffix here would address the thread by its stable identity and be
	// rejected as an unknown bare ID once an identity replacement has moved the
	// live thread ID. An empty ThreadID lets the remote resolve the ref, which
	// is stable-aware. The ref's suffix stays this hub's local routing key.
	remote.ThreadID = params.ThreadID
	// The remote client is shared by every controller relay for this host, so
	// controller-level replacement semantics must never reach it: the remote
	// hub's replaceSubscription read scopes the whole connection to this one
	// thread, silently dropping every other remote thread's subscription while
	// their local routing entries stayed live. Replacement is a controller-side
	// concept — app_relay.go applies it to the controller's own subscriptions —
	// and SubscribeThread clears the flag for the same reason.
	// The snapshot read must not subscribe either. This source's subscription is
	// established solely by SubscribeThread, which owns the one remote
	// subscription per thread and its thread/unsubscribe on teardown. A
	// subscribed read here would attach the shared connection to this thread
	// with no local routing entry tracking it, so nothing would drop it when the
	// relay never attaches (an empty thread ID, a deletion fence, a failed
	// subscribe) and the long-lived connection would keep forwarding that thread
	// — into a notification stream nothing is draining — for the rest of its
	// life. The relay path subscribes explicitly (app_relay.go startRelay), so
	// no subscription is lost.
	remote = stripRemoteSubscription(remote)
	var out appwire.ThreadReadResponse
	if err := s.callOn(ctx, client, appwire.MethodThreadRead, remote, &out); err != nil {
		return appwire.ThreadReadResponse{}, err
	}
	if err := translateRemoteWindowCursors(out.Thread.Turns, out.Window, ref.String(), remoteItemPagingKey(s.id, ref.ThreadID)); err != nil {
		return appwire.ThreadReadResponse{}, err
	}
	return out, nil
}

// ReadThreadMetadata forwards evener/thread/metadata/read to a remote peer so
// the peer takes its own non-relaying direct snapshot path without acquiring or
// mutating relay state. When a peer does not implement the method, it falls
// back to a non-subscribing thread/read only when that same peer negotiated
// SessionTools (the capability floor that honors bridge-origin snapshot reads);
// earlier peers force a daemon subscription on thread/read, so we propagate
// MethodNotFound and leave the shared peer connection unsubscribed.
func (s *RemoteHubSource) ReadThreadMetadata(ctx context.Context, rawRef string) (appwire.ThreadReadResponse, error) {
	if err := ctx.Err(); err != nil {
		return appwire.ThreadReadResponse{}, err
	}
	ref, err := s.toRemoteRef(rawRef, "")
	if err != nil {
		return appwire.ThreadReadResponse{}, err
	}
	client, err := s.resolveClient(ctx)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return appwire.ThreadReadResponse{}, cerr
		}
		return appwire.ThreadReadResponse{}, s.mapConnectError(err)
	}
	var out appwire.ThreadReadResponse
	err = s.callOn(ctx, client, appwire.MethodEvenerThreadMetadataRead, appwire.ThreadMetadataReadParams{Ref: ref.String()}, &out)
	if err == nil {
		return out, nil
	}
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeMethodNotFound {
		return appwire.ThreadReadResponse{}, err
	}
	if !client.Features().SessionTools {
		return appwire.ThreadReadResponse{}, err
	}
	fallback := stripRemoteSubscription(appwire.ThreadReadParams{
		Ref:          ref.String(),
		IncludeTurns: false,
		Subscribe:    false,
	})
	var fallbackOut appwire.ThreadReadResponse
	if err := s.callOn(ctx, client, appwire.MethodThreadRead, fallback, &fallbackOut); err != nil {
		return appwire.ThreadReadResponse{}, err
	}
	return fallbackOut, nil
}

// stripRemoteSubscription removes the controller's subscription intent from a
// plain remote read. A remote subscription is created by SubscribeThread and by
// nothing else: it is the controller relay that owns the attach — it holds the
// returned channel open, re-attaches it through its recovery path, and retires
// it with thread/unsubscribe when the relay ends (remote_hub_subscription.go).
// A read that forwarded Subscribe would make the remote hub register a second,
// persistent subscription nothing on this side owns or can retire: an orphan
// that outlives the read. ReplaceSubscription is stripped for a sharper reason —
// it is connection-scoped on the shared per-host client, so forwarding it would
// drop every other thread's remote subscription while their local routing
// entries stayed live.
func stripRemoteSubscription(params appwire.ThreadReadParams) appwire.ThreadReadParams {
	params.Subscribe = false
	params.ReplaceSubscription = false
	return params
}

func (s *RemoteHubSource) ListTurns(ctx context.Context, params appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
	ref, err := s.toRemoteRef(params.Ref, params.ThreadID)
	if err != nil {
		return appwire.ThreadTurnsListResponse{}, err
	}
	client, err := s.clientForCall(ctx)
	if err != nil {
		return appwire.ThreadTurnsListResponse{}, err
	}
	if outlineUnsupportedForPeer(client.Features(), params.ItemsView) {
		return appwire.ThreadTurnsListResponse{}, appwire.OutlineUnsupported()
	}
	params.ItemLimit = clampLegacyItemLimit(client.Features(), params.ItemLimit)
	remote := params
	if strings.TrimSpace(params.Ref) == "" && strings.TrimSpace(params.ThreadID) != "" {
		// Bare-session lookup: omit Ref so the remote hub resolves the exact
		// session/past ID instead of matching a post-thread/clear replacement
		// daemon via its stable workspace Ref.
		remote.Ref = ""
	} else {
		remote.Ref = ref.String()
	}
	// Preserve the caller's ThreadID for the same reason ReadThread does: a bare
	// threadId the remote cannot resolve is rejected, while an empty one lets
	// the remote resolve the (stable-aware) ref.
	remote.ThreadID = params.ThreadID
	controllerRef := remoteItemPagingKey(s.id, ref.ThreadID)
	if remote.TurnWindow != nil && remote.Cursor != "" {
		remote.Cursor, err = appitempaging.TranslateWindowCursorRef(remote.Cursor, controllerRef, ref.String())
		if err != nil {
			return appwire.ThreadTurnsListResponse{}, err
		}
	}
	var out appwire.ThreadTurnsListResponse
	if err := s.callOn(ctx, client, appwire.MethodThreadTurnsList, remote, &out); err != nil {
		return appwire.ThreadTurnsListResponse{}, err
	}
	if err := translateRemoteWindowCursors(out.Data, out.Window, ref.String(), controllerRef); err != nil {
		return appwire.ThreadTurnsListResponse{}, err
	}
	return out, nil
}

// translateRemoteWindowCursors makes a packed remote page belong to the
// controller namespace without packing its already-bounded items a second
// time. Fetches stay controller-resolved; window continuations are translated
// back to the owning hub only when RemoteHubSource.ListTurns follows them.
func translateRemoteWindowCursors(turns []appwire.Turn, window *appwire.ThreadWindowResult, remoteRef, controllerRef string) error {
	for turnIndex := range turns {
		turn := &turns[turnIndex]
		for itemIndex := range turn.Items {
			item := &turn.Items[itemIndex]
			if item.FetchCursor == "" {
				continue
			}
			translated, err := appitempaging.TranslateFetchCursorRef(
				item.FetchCursor, remoteRef, controllerRef, appitempaging.FetchCursorOriginRemoteSource,
			)
			if err != nil {
				return err
			}
			item.FetchCursor = translated
		}
		if turn.Elision != nil && turn.Elision.ContinuationCursor != "" {
			translated, err := appitempaging.TranslateWindowCursorRef(turn.Elision.ContinuationCursor, remoteRef, controllerRef)
			if err != nil {
				return err
			}
			turn.Elision.ContinuationCursor = translated
		}
	}
	if window != nil && window.ContinuationCursor != "" {
		translated, err := appitempaging.TranslateWindowCursorRef(window.ContinuationCursor, remoteRef, controllerRef)
		if err != nil {
			return err
		}
		window.ContinuationCursor = translated
	}
	return nil
}

// FetchSessionImage fetches one image out of the owning host's own local
// session state, for the controller routes that serve a remote session's
// host-qualified image URLs (multi-host component 05). It resolves the
// attached-only client like every other remote call — an unattached or unknown
// host is refused typed and never dialed, so this path can never fall back to a
// local read — and the response needs no translation: it carries bytes and a
// media type, not refs.
func (s *RemoteHubSource) FetchSessionImage(ctx context.Context, params appwire.SessionImageParams) (appwire.SessionImageResponse, error) {
	var out appwire.SessionImageResponse
	if err := s.call(ctx, appwire.MethodEvenerSessionImage, params, &out); err != nil {
		return appwire.SessionImageResponse{}, err
	}
	return out, nil
}

// FetchSessionDocument reads one document out of the owning host's own session
// folder, for the controller's /doc/file proxy (S7). Like FetchSessionImage it
// is attached-only and needs no translation: it carries bytes, not refs.
func (s *RemoteHubSource) FetchSessionDocument(ctx context.Context, params appwire.SessionDocumentParams) (appwire.SessionDocumentResponse, error) {
	var out appwire.SessionDocumentResponse
	if err := s.call(ctx, appwire.MethodEvenerSessionDocument, params, &out); err != nil {
		return appwire.SessionDocumentResponse{}, err
	}
	return out, nil
}

// FetchSessionDocumentChunk reads one bounded window of a document from the
// owning host's session folder.
func (s *RemoteHubSource) FetchSessionDocumentChunk(ctx context.Context, params appwire.SessionDocumentChunkParams) (appwire.SessionDocumentChunkResponse, error) {
	var out appwire.SessionDocumentChunkResponse
	if err := s.call(ctx, appwire.MethodEvenerSessionDocumentChunk, params, &out); err != nil {
		return appwire.SessionDocumentChunkResponse{}, err
	}
	return out, nil
}

// SearchFiles forwards one session-scoped evener/files/search request to the
// owning remote host's hub using the attached-only RPC channel.
func (s *RemoteHubSource) SearchFiles(ctx context.Context, params appwire.FilesSearchParams) (appwire.FilesSearchResponse, error) {
	var out appwire.FilesSearchResponse
	if err := s.call(ctx, appwire.MethodEvenerFilesSearch, params, &out); err != nil {
		return appwire.FilesSearchResponse{}, err
	}
	if out.Items == nil {
		out.Items = []appwire.FileSearchItem{}
	}
	return out, nil
}

// ReadSessionActivity reads the host's own live sessions' pulse meters for the
// controller's evener/activity/read (S5). Refs are rewritten into the host's
// namespace on the way out and back into the controller's on the way in; a
// session the controller cannot address (one of the host's own hosts) is
// dropped rather than failing the read.
func (s *RemoteHubSource) ReadSessionActivity(ctx context.Context, params appwire.ActivityReadParams) (appwire.ActivityReadResponse, error) {
	remote := appwire.ActivityReadParams{}
	for _, raw := range params.Refs {
		ref, err := s.toRemoteRef(raw, "")
		if err != nil {
			return appwire.ActivityReadResponse{}, err
		}
		remote.Refs = append(remote.Refs, ref.String())
	}
	var out appwire.ActivityReadResponse
	if err := s.call(ctx, appwire.MethodEvenerActivityRead, remote, &out); err != nil {
		return appwire.ActivityReadResponse{}, err
	}
	sessions := make([]appwire.SessionActivity, 0, len(out.Sessions))
	for _, session := range out.Sessions {
		ref, err := s.fromRemoteRefString(session.Ref)
		if err != nil || ref == "" {
			continue
		}
		session.Ref = ref
		sessions = append(sessions, session)
	}
	return appwire.ActivityReadResponse{Sessions: sessions}, nil
}

func (s *RemoteHubSource) ListModels(ctx context.Context, params appwire.ModelListParams) (appwire.ModelListResponse, error) {
	var out appwire.ModelListResponse
	if err := s.call(ctx, appwire.MethodModelList, params, &out); err != nil {
		return appwire.ModelListResponse{}, err
	}
	return out, nil
}

// remoteHubItemCursorProjectionVersion identifies cursor identities minted by
// RemoteHubSource. It is independent of the remote hub's own projection fence.
const remoteHubItemCursorProjectionVersion uint16 = 1

var remoteHubItemIncarnationSequence atomic.Uint64

// remoteItemPagingState retains the remote hub's opaque item cursor behind a
// controller-owned cursor, keyed by the controller ref that cursor names.
type remoteItemPagingState struct {
	identity appitempaging.CursorIdentity
	native   string
	// candidates is the chronological window observed under identity: every page
	// fetched for this continuation, merged. It is more than the page just
	// fetched because the remote hub returns only a tail page per request, so a
	// complete page (native == "") is the oldest page, not the whole transcript.
	// Retaining the merged window lets the hub's size packer mint a continuation
	// from identity AND lets any boundary observed under identity be replayed
	// locally, instead of failing ValidateCursorBoundary against the tail alone.
	candidates []appitempaging.TranscriptItemCandidate
	// spans records the runs of retained candidates the window observed without a
	// hole, oldest first and maximally merged. A forward page that resumes above
	// the retained window without provably abutting it leaves a run of its own:
	// the positions between the two may hold items this source never fetched (and
	// may equally hold none at all, because a logical group with no visible items
	// still consumes an entry ordinal — apptranscript.groupedAppTurnProjection).
	// The remote cursor stays the authority for whatever lives there, so the
	// window keeps its incarnation and a client's live cursors survive the append,
	// but no locally served answer may cross the stretch between two runs.
	spans []remoteItemSpan
	// complete marks a page the remote hub returned in full (it named no older
	// cursor).
	complete bool
	// head is the newest position observed for this thread at the last fresh
	// page, so a later fresh page whose newest position precedes it is
	// recognized as a divergent transcript and the incarnation rotates.
	head    appwire.ThreadItemPosition
	hasHead bool
	// history is the history identity the remote read the last page recorded
	// into the window under; a continuation served from the window carries it.
	history HistoryIdentity
}

// remoteItemSpan is one run of retained candidates this source observed as a
// provably contiguous stretch of the remote transcript: every position between
// lower and upper was observed, either by a single page or by pages shown to abut
// in that run. A page returned for a retained remote cursor continues the page
// that cursor was minted from (the remote hub's own sequence has nothing between
// them), so continuations extend the run they were fetched from — which is what
// lets a span a forward append left be filled piecewise.
type remoteItemSpan struct {
	lower appwire.ThreadItemPosition
	upper appwire.ThreadItemPosition
}

// remoteItemPagingCapacity bounds retained continuations. An evicted entry
// turns its outstanding cursor into a typed stale error, exactly like the
// bounded local-daemon item snapshot cache.
const remoteItemPagingCapacity = 64

// remoteItemPagingCandidateCapacity and remoteItemPagingByteCapacity bound one
// continuation's retained candidate window. Every page is merged into the
// retained window so a complete page's earlier boundaries stay answerable, so
// an unbounded window would grow to the whole transcript and to every tool
// output in it.
const (
	remoteItemPagingCandidateCapacity = 1024
	remoteItemPagingByteCapacity      = 8 << 20
)

type remoteItemPagingCache struct {
	mu      sync.Mutex
	entries map[string]remoteItemPagingState
	order   []string
}

func (c *remoteItemPagingCache) put(key string, state remoteItemPagingState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]remoteItemPagingState)
	}
	// Recency is stamped on commit, matching itemSnapshotStateCache's
	// MoveToFront-on-put: a re-put of an already retained key moves it to the
	// back so eviction reclaims the least recently committed continuation, not
	// the one an actively paging thread just advanced.
	if index := slices.Index(c.order, key); index >= 0 {
		c.order = append(c.order[:index], c.order[index+1:]...)
	}
	c.order = append(c.order, key)
	c.entries[key] = state
	for len(c.order) > remoteItemPagingCapacity {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.entries, oldest)
	}
}

func (c *remoteItemPagingCache) peek(key string) (remoteItemPagingState, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	state, ok := c.entries[key]
	return state, ok
}

// remoteItemPagingKey is the controller-side ref that names one remote thread
// in the controller namespace; it identifies both the retained continuation
// and the identity fence minted into the controller's cursor.
func remoteItemPagingKey(sourceID, threadID string) string {
	return appwire.Ref{SourceID: sourceID, ThreadID: threadID}.String()
}

// ListItemCandidates serves the controller's item-mode turn page for a remote
// thread. The remote hub's opaque cursor never reaches the controller: each
// page mints (or continues) a controller-owned identity, and the remote cursor
// is retained behind it.
func (s *RemoteHubSource) ListItemCandidates(ctx context.Context, params appwire.ThreadTurnsListParams) (ItemCandidateResult, error) {
	// A before beside a cursor moves the cursor's boundary, whoever calls.
	params, err := appitempaging.ApplyBefore(params)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	ref, err := s.toRemoteRef(params.Ref, params.ThreadID)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	key := remoteItemPagingKey(s.id, ref.ThreadID)
	if params.ItemsView == appwire.ItemsViewOutline {
		client, err := s.clientForCall(ctx)
		if err != nil {
			return ItemCandidateResult{}, err
		}
		if outlineUnsupportedForPeer(client.Features(), params.ItemsView) {
			return ItemCandidateResult{}, appwire.OutlineUnsupported()
		}
		return s.remoteHubOutlineListItemCandidates(ctx, client, ref, key, params)
	}
	// Hold the per-thread paging lock from the retained-state peek through the
	// remote page and its put, exactly as LocalDaemonSource does: the retained
	// remote cursor and its controller identity are one read-modify-write unit.
	// Every writer of this key's state takes the same lock, so one peek answers
	// this call.
	unlock := s.itemPagingLocks.lock(key)
	defer unlock()
	state, hasState := s.itemPaging.peek(key)
	// A complete page's continuation is answered from the retained window, so a
	// host that disconnected after the page was read keeps its retained page
	// continuable (#8069). Settled work never resolves a client; work retained
	// while it ran is asked about first, when the host can answer.
	if params.Cursor != "" && hasState && state.complete {
		if err := ctx.Err(); err != nil {
			return ItemCandidateResult{}, err
		}
		// The view's own limit applies: the retained window bounds the page, and
		// there is no connection here to ask for the peer's legacy cap.
		itemLimit, err := appwire.NormalizeTranscriptItemLimitForView(params.ItemLimit, params.ItemsView)
		if err != nil {
			return ItemCandidateResult{}, err
		}
		retained, err := continueCompleteRemoteItemPage(params.Cursor, state, params.ItemsView, itemLimit)
		if err != nil || !remoteCandidatesUnsettled(retained.Candidates.Candidates) {
			return retained, err
		}
		return s.refreshCompleteRemoteItemPage(ctx, key, ref, params, state, itemLimit, retained)
	}
	// Everything below forwards to the remote hub, so the client is resolved here,
	// immediately before the request that needs it.
	client, err := s.clientForCall(ctx)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	params.ItemLimit = clampLegacyItemLimit(client.Features(), params.ItemLimit)
	itemLimit, err := appwire.NormalizeTranscriptItemLimitForView(params.ItemLimit, params.ItemsView)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	remote := params
	remote.Ref = ref.String()
	remote.ThreadID = params.ThreadID
	remote.ItemLimit = itemLimit
	// ApplyBefore spends a before that rode a cursor, so a before still set here
	// is cursorless: forward it and let the remote hub mint its own cursor at
	// that boundary (#3176). The page it returns is joined to the retained
	// window below, so other viewers' cursors survive it.
	remote.Before = params.Before

	if params.Cursor == "" {
		remote.Cursor = ""
		candidates, native, history, err := s.remoteItemPage(ctx, client, remote)
		if err != nil {
			return ItemCandidateResult{}, remoteCursorlessBeforeRefusal(params, err)
		}
		if params.Before != nil {
			return s.recordRemoteBeforePage(key, *params.Before, candidates, native, history)
		}
		if err := validateRemotePageCursor(native, candidates); err != nil {
			return ItemCandidateResult{}, err
		}
		identity, head, hasHead := s.remoteItemPageIdentity(key, candidates)
		return s.recordRemoteItemPage(key, identity, candidates, native, history, head, hasHead, nil)
	}

	if !hasState {
		return ItemCandidateResult{}, appwire.TranscriptItemCursorStale()
	}
	before, err := appitempaging.DecodeCursor(params.Cursor, state.identity)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	// The decoded boundary is a fence, not free-form input: it must still name an
	// item the retained window observed before it is rebased and forwarded,
	// otherwise a caller that keeps a valid identity but moves the boundary would
	// page the remote from a position this incarnation never proved.
	if err := appitempaging.ValidateCursorBoundary(state.candidates, before); err != nil {
		return ItemCandidateResult{}, err
	}
	// Packing can drop the oldest selected item after the cursor is minted, so
	// the caller's boundary may be newer than the retained page boundary; the
	// retained remote cursor is rebased onto the caller's boundary before it is
	// replayed against the remote hub.
	native, err := appitempaging.RebaseCursor(state.native, before)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	remote.Cursor = native
	candidates, next, history, err := s.remoteItemPage(ctx, client, remote)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	// A remote hub is a separate process, possibly a different version: its
	// continuation page is held to the contract LocalDaemonSource holds the
	// daemon's to, so a stale or repeating answer cannot be cached and re-served
	// under a live controller cursor.
	candidates, err = validateRemoteContinuationPage(native, next, before, candidates)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	// The requested boundary was validated under state.identity, so a page that
	// contradicts the retained window means the transcript was rewritten after
	// the cursor was minted. Answering under a rotated identity would splice old
	// and new history together, so the continuation fails closed instead.
	if _, compatible := remoteMergeCandidates(state.candidates, candidates); !compatible {
		return ItemCandidateResult{}, appwire.TranscriptItemCursorStale()
	}
	return s.recordRemoteItemPage(key, state.identity, candidates, next, history, state.head, state.hasHead, &before)
}

// ReadItemCandidates materializes a remote item-mode thread read into the
// private candidate contract. It issues its own read and mints the same
// identity ItemCandidatesFromRead does.
func (s *RemoteHubSource) ReadItemCandidates(ctx context.Context, params appwire.ThreadReadParams) (ItemCandidateResult, error) {
	ref, err := s.toRemoteRef(params.Ref, params.ThreadID)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	client, err := s.clientForCall(ctx)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	if outlineUnsupportedForPeer(client.Features(), params.ItemsView) {
		return ItemCandidateResult{}, appwire.OutlineUnsupported()
	}
	params.ItemLimit = clampLegacyItemLimit(client.Features(), params.ItemLimit)
	remote := params
	remote.Ref = ref.String()
	remote.ThreadID = params.ThreadID
	remote.IncludeTurns = true
	remote = stripRemoteSubscription(remote)
	var out appwire.ThreadReadResponse
	if err := s.callOn(ctx, client, appwire.MethodThreadRead, remote, &out); err != nil {
		return ItemCandidateResult{}, err
	}
	return s.ItemCandidatesFromRead(ctx, params, out)
}

// FetchHistoryItems hydrates full items on the remote hub's versioned history
// method. The method has no legacy fallback: an older peer is refused and the
// caller leaves the outline row collapsed.
func (s *RemoteHubSource) FetchHistoryItems(ctx context.Context, params appwire.ThreadHistoryItemsFetchParams) (appwire.ThreadHistoryItemsFetchResponse, error) {
	if err := appwire.ValidateThreadHistoryItemsFetchParams(params); err != nil {
		return appwire.ThreadHistoryItemsFetchResponse{}, err
	}
	ref, err := s.toRemoteRef(params.Ref, params.ThreadID)
	if err != nil {
		return appwire.ThreadHistoryItemsFetchResponse{}, err
	}
	client, err := s.clientForCall(ctx)
	if err != nil {
		return appwire.ThreadHistoryItemsFetchResponse{}, err
	}
	if !client.Features().HistoryOutlineV1 {
		return appwire.ThreadHistoryItemsFetchResponse{}, appwire.OutlineUnsupported()
	}
	remote := params
	remote.Ref = ref.String()
	remote.ThreadID = params.ThreadID
	var out appwire.ThreadHistoryItemsFetchResponse
	if err := s.callOn(ctx, client, appwire.MethodThreadHistoryItemsFetch, remote, &out); err != nil {
		return out, err
	}
	return out, nil
}

// FetchTranscriptItem re-reads a remote item through the ordinary translated
// read path. The controller's fetch cursor never crosses the remote boundary:
// its source identity and addressed position are resolved here, after actor,
// authorship, ref, and image routes have their controller-visible spellings.
// journal names the peer session that answered the read which minted the
// cursor; the cursor binds the requested ref, and that ref can outlive the
// session it was minted for, so the reread names the journal instead of
// letting the ref alone pick one.
func (s *RemoteHubSource) FetchTranscriptItem(
	ctx context.Context,
	ref string,
	journal string,
	identity appitempaging.CursorIdentity,
	cursor appitempaging.FetchCursor,
) (appwire.SessionFetchResponse, error) {
	sourceIncarnation, ok := appwire.ThreadWindowSourceIncarnation(identity.Incarnation)
	if !ok {
		return appwire.SessionFetchResponse{}, appwire.TranscriptItemCursorStale()
	}
	readParams := appwire.ThreadReadParams{Ref: ref, ThreadID: journal, IncludeTurns: true, ItemsView: string(appwire.TurnItemsViewFragment), ItemLimit: appwire.TranscriptItemPageLimit}
	response, err := s.ReadThread(ctx, readParams)
	if err != nil {
		return appwire.SessionFetchResponse{}, err
	}
	candidates, err := appitempaging.CandidatesFromTurns(response.Thread.Turns)
	if err != nil {
		return appwire.SessionFetchResponse{}, err
	}
	candidate, ok := remoteCandidateAt(candidates, cursor.Position)
	if !ok {
		return appwire.SessionFetchResponse{}, appwire.FetchUnavailableRemote()
	}
	if response.Snapshot != nil {
		if response.Snapshot.Incarnation != sourceIncarnation {
			return appwire.SessionFetchResponse{}, appwire.TranscriptItemCursorStale()
		}
	} else {
		result, err := s.ItemCandidatesFromRead(ctx, readParams, response)
		if err != nil {
			return appwire.SessionFetchResponse{}, err
		}
		if result.Identity.ThreadRef != identity.ThreadRef || result.Identity.Incarnation != sourceIncarnation {
			return appwire.SessionFetchResponse{}, appwire.TranscriptItemCursorStale()
		}
	}
	return appitempaging.BuildFetchResponse(candidate.Item, identity, cursor)
}

// remoteRetainedItemMaxBytes bounds one item this controller reassembles from
// an owning hub's retained fetch ranges. It matches the hub-side canonical
// store budget, so a remote hub cannot make the controller buffer more than
// the owner itself would retain.
const remoteRetainedItemMaxBytes = 256 << 20

// FetchRetainedItem resolves the owning hub's retained canonical encoding of
// the item a fetch cursor names.
//
// A controller that retains a remote window's item must keep the exact bytes
// behind the window's cursor, not a later ordinary re-read: a file-backed image
// descriptor can change without an item-version change, and the re-read would
// then describe different bytes under the same cursor. The controller forwards
// the owning hub's token (the alias recorded when the window was retained) to
// the owner as a fetch-cursor read; the owner answers that read from the entry
// it retained when it minted the cursor. Range responses are capped, so the
// complete encoding is assembled from consecutive offsets. A token the owner
// no longer holds reports typed stale/unavailable, and an owner that predates
// token resolution answers with no fetch at all: both report resolved false so
// the caller keeps its ordinary re-read behavior.
func (s *RemoteHubSource) FetchRetainedItem(
	ctx context.Context,
	ref string,
	identity appitempaging.CursorIdentity,
	cursor appitempaging.FetchCursor,
) (appwire.ThreadItem, bool, error) {
	var item appwire.ThreadItem
	remoteRef, err := s.toRemoteRef(ref, "")
	if err != nil {
		return item, false, err
	}
	ownerIdentity := identity
	ownerIdentity.ThreadRef = remoteRef.String()
	ownerCursor := cursor
	ownerCursor.Offset = 0
	var canonical bytes.Buffer
	var total uint64
	for {
		encoded, err := appitempaging.EncodeFetchCursor(ownerIdentity, ownerCursor)
		if err != nil {
			return item, false, err
		}
		response, err := s.ReadThread(ctx, appwire.ThreadReadParams{Ref: ref, FetchCursor: encoded})
		if err != nil {
			return item, false, err
		}
		if response.Fetch == nil {
			return item, false, nil
		}
		fragment, err := base64.StdEncoding.DecodeString(response.Fetch.Data)
		if err != nil || response.Fetch.Offset != ownerCursor.Offset || len(fragment) == 0 {
			return item, false, appwire.TranscriptItemCursorStale()
		}
		if canonical.Len() != 0 && response.Fetch.TotalLength != total {
			// A later range described a different item; its bytes cannot be
			// concatenated with the ranges already assembled.
			return item, false, appwire.TranscriptItemCursorStale()
		}
		total = response.Fetch.TotalLength
		if total == 0 || total > remoteRetainedItemMaxBytes {
			return item, false, appwire.FetchUnavailableRemote()
		}
		canonical.Write(fragment)
		if uint64(canonical.Len()) > total {
			return item, false, appwire.TranscriptItemCursorStale()
		}
		if uint64(canonical.Len()) == total {
			break
		}
		ownerCursor.Offset = uint64(canonical.Len())
	}
	if err := json.Unmarshal(canonical.Bytes(), &item); err != nil {
		return appwire.ThreadItem{}, false, appwire.TranscriptItemCursorStale()
	}
	if item.Position == nil || *item.Position != cursor.Position || item.Version != cursor.ItemVersion {
		// The owner's retained entry does not describe the item the cursor
		// fences; never retain bytes the item-version fence rejects.
		return appwire.ThreadItem{}, false, nil
	}
	return item, true, nil
}

// TranslateItem applies the item-level translation a remote thread read
// applies to every item: manager and authorship refs move into the controller
// namespace, a hub-authored delegate payload's child ref does too, and the
// remote hub's own origin-relative image routes become the host-qualified
// controller routes this hub proxies. Callers that resolve one retained
// encoding directly, rather than reading a whole thread, use it so the bytes
// they keep are the encoding the window showed.
func (s *RemoteHubSource) TranslateItem(item appwire.ThreadItem) appwire.ThreadItem {
	s.translateItemRefs(&item)
	rewriteItemImageURLs(s.id, &item)
	return item
}

// ItemCandidatesFromRead converts an already-materialized remote item read
// into the controller's candidate contract without issuing another read, so
// the cursor minted from thread/read stays continuable through
// thread/turns/list.
func (s *RemoteHubSource) ItemCandidatesFromRead(ctx context.Context, params appwire.ThreadReadParams, response appwire.ThreadReadResponse) (ItemCandidateResult, error) {
	if err := ctx.Err(); err != nil {
		return ItemCandidateResult{}, err
	}
	ref, err := s.toRemoteRef(params.Ref, params.ThreadID)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	key := remoteItemPagingKey(s.id, ref.ThreadID)
	candidates, err := appitempaging.CandidatesFromTurns(response.Thread.Turns)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	// A remote hub is a separate process, possibly a different version: its
	// fragments must satisfy the same strictly-increasing, uniquely-keyed contract
	// the local daemon source validates before anything is merged or cached, or a
	// misbehaving remote could poison the retained cursor identity for later
	// continuations. Position.Item is a sparse content-part index under
	// transcriptindex, so strictly increasing positions within an entry are valid
	// even when hidden or collapsed parts leave gaps.
	if err := appitempaging.ValidateCandidates(candidates); err != nil {
		return ItemCandidateResult{}, err
	}
	if params.ItemsView == appwire.ItemsViewOutline && !savedIndexFallbackRead(response) {
		return shapeOutlineReadCandidates(params, response, candidates, appitempaging.CursorIdentity{
			ThreadRef:         key,
			ProjectionVersion: remoteHubItemCursorProjectionVersion,
		})
	}
	// The read is already materialized, but minting its controller identity and
	// replacing the retained cursor is the same read-modify-write unit as a
	// paged continuation, so it takes the same per-thread lock.
	unlock := s.itemPagingLocks.lock(key)
	defer unlock()
	// The remote hub's read cursor is retained behind the controller identity, so
	// it must canonically name the window it arrived with before it can be rebased
	// onto a controller boundary later.
	if err := validateRemotePageCursor(response.OlderCursor, candidates); err != nil {
		return ItemCandidateResult{}, err
	}
	identity, head, hasHead := s.remoteItemPageIdentity(key, candidates)
	return s.recordRemoteItemPage(key, identity, candidates, response.OlderCursor, ReadHistoryIdentity(response), head, hasHead, nil)
}

// savedIndexFallbackRead reports a read the owning hub answered from its saved
// index after the live read failed or came back empty. The fallback request
// copy asks for full view, so its page is full-body history whose continuation
// is retained rather than a stateless outline projection.
func savedIndexFallbackRead(response appwire.ThreadReadResponse) bool {
	return response.ServingFacts != nil &&
		response.ServingFacts.ServedFrom == "saved-index" &&
		response.ServingFacts.FallbackReason != ""
}

// ItemCandidatesFromLegacyPage converts the supplied compatibility reread
// without asking the remote hub to understand the controller's fetch cursor.
// Unlike ItemCandidatesFromRead it is a pure conversion: a window read selects
// several ranges from the same transcript, and retaining each selection would
// rotate the cursor an ordinary item continuation of that thread still uses.
func (s *RemoteHubSource) ItemCandidatesFromLegacyPage(ctx context.Context, params appwire.ThreadReadParams, response appwire.ThreadReadResponse) (ItemCandidateResult, error) {
	if err := ctx.Err(); err != nil {
		return ItemCandidateResult{}, err
	}
	ref, err := s.toRemoteRef(params.Ref, params.ThreadID)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	candidates, err := appitempaging.CandidatesFromTurns(response.Thread.Turns)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	if err := appitempaging.ValidateCandidates(candidates); err != nil {
		return ItemCandidateResult{}, err
	}
	// The identity names the history the reread came from, so a compatibility
	// fetch can compare it against the cursor it was minted with. The snapshot
	// incarnation is stable across every range selected from one read.
	key := remoteItemPagingKey(s.id, ref.ThreadID)
	state, retained := s.itemPaging.peek(key)
	var cursorIdentity appitempaging.CursorIdentity
	if retained {
		cursorIdentity = state.identity
	} else {
		cursorIdentity = s.compatRemoteItemIdentity(key)
	}
	if response.Snapshot != nil && response.Snapshot.Incarnation != "" {
		cursorIdentity.Incarnation = response.Snapshot.Incarnation
	}
	return ItemCandidateResult{
		Candidates: appitempaging.TranscriptItemWindow{Candidates: candidates},
		Identity:   cursorIdentity,
		Exhausted:  response.OlderCursor == "",
		History:    ReadHistoryIdentity(response),
	}, nil
}

// compatRemoteItemIdentity names the history a compatibility conversion came
// from when the peer reported neither a snapshot nor ordinary paging state. It
// is a function of the thread alone, so every conversion of that thread mints
// the same identity: an unchanged window's continuation and fetch keep
// validating instead of failing stale the moment a conversion runs again. A
// fresh incarnation here would make each conversion a different view.
func (s *RemoteHubSource) compatRemoteItemIdentity(key string) appitempaging.CursorIdentity {
	sum := sha256.Sum256([]byte(key))
	return appitempaging.CursorIdentity{
		ThreadRef:         key,
		Incarnation:       "remote-hub-compat-" + hex.EncodeToString(sum[:8]),
		ProjectionVersion: remoteHubItemCursorProjectionVersion,
	}
}

// remoteItemPage issues one remote item-mode turn page and returns its
// positioned candidates, the remote cursor for the next older page, and the
// history identity the remote read it under.
func (s *RemoteHubSource) remoteItemPage(ctx context.Context, client *appwire.Client, remote appwire.ThreadTurnsListParams) ([]appitempaging.TranscriptItemCandidate, string, HistoryIdentity, error) {
	var out appwire.ThreadTurnsListResponse
	if err := s.callOn(ctx, client, appwire.MethodThreadTurnsList, remote, &out); err != nil {
		return nil, "", HistoryIdentity{}, err
	}
	candidates, err := appitempaging.CandidatesFromTurns(out.Data)
	if err != nil {
		return nil, "", HistoryIdentity{}, err
	}
	if err := appitempaging.ValidateCandidates(candidates); err != nil {
		return nil, "", HistoryIdentity{}, err
	}
	return candidates, out.NextCursor, PageHistoryIdentity(out), nil
}

// remoteHubOutlineListItemCandidates continues a stateless outline page with
// one remote turns page, fenced by the cursor's incarnation.
func (s *RemoteHubSource) remoteHubOutlineListItemCandidates(
	ctx context.Context,
	client *appwire.Client,
	ref appwire.Ref,
	key string,
	params appwire.ThreadTurnsListParams,
) (ItemCandidateResult, error) {
	base := params
	base.Ref = ref.String()
	base.ThreadID = params.ThreadID
	base.Cursor = ""
	base.ItemsView = appwire.ItemsViewOutline
	return shapeOutlineListCandidates(params, appitempaging.CursorIdentity{
		ThreadRef:         key,
		ProjectionVersion: remoteHubItemCursorProjectionVersion,
	}, func(before *appwire.ThreadItemPosition, itemLimit int) (appwire.ThreadTurnsListResponse, error) {
		remote := base
		remote.Before = before
		remote.ItemLimit = itemLimit
		var out appwire.ThreadTurnsListResponse
		if err := s.callOn(ctx, client, appwire.MethodThreadTurnsList, remote, &out); err != nil {
			return appwire.ThreadTurnsListResponse{}, err
		}
		return out, nil
	}, appitempaging.CandidatesFromTurns)
}

// validateRemotePageCursor validates the cursor a remote page carries before the
// source retains it as the remote cursor behind a controller identity. A cursor is
// retained only when it canonically names the page that carried it: both sides of
// this stack mint it at exactly the packed page's oldest item
// (cmd/evener-hub's packedOlderCursor for a live page,
// apptranscript.ItemWindowOptions for a past one), so a cursor naming any other
// position came from a different page or a different observation and cannot be
// rebased onto a controller boundary without paging a region this window never
// proved. A page that names a continuation but carries no item has no boundary to
// canonicalize against at all, and retaining its cursor would re-ask the remote
// for the same unnamed page forever.
func validateRemotePageCursor(next string, candidates []appitempaging.TranscriptItemCandidate) error {
	if next == "" {
		return nil
	}
	if len(candidates) == 0 {
		return appwire.TranscriptItemCursorStale()
	}
	canonical, err := appitempaging.RebaseCursor(next, candidates[0].Position)
	if err != nil {
		return err
	}
	if canonical != next {
		return appwire.TranscriptItemCursorStale()
	}
	return nil
}

// validateRemoteContinuationPage applies to a remote continuation page the checks
// LocalDaemonSource applies to the daemon's, and clips the page to the requested
// boundary the same way, before the caller retains either the returned cursor or
// the page:
//
//   - the returned cursor must carry the identity of the cursor that was sent and
//     canonically name this page (validateRemotePageCursor), so a remote answering
//     from another incarnation, or handing back a page it already served, cannot
//     rotate or re-cache the retained window under a live controller cursor;
//   - the page must make strict backward progress past the boundary the remote was
//     asked to continue from. Items the remote re-reports at or above that boundary
//     are dropped rather than re-served, exactly as the local engine
//     drops them, and a page with nothing older is stale: a repeated page would
//     otherwise be cached and mint a controller cursor that never advances.
func validateRemoteContinuationPage(
	request, next string,
	before appwire.ThreadItemPosition,
	candidates []appitempaging.TranscriptItemCandidate,
) ([]appitempaging.TranscriptItemCandidate, error) {
	if next != "" && len(candidates) > 0 {
		boundary := candidates[0].Position
		requestCanonical, err := appitempaging.RebaseCursor(request, boundary)
		if err != nil {
			return nil, err
		}
		nextCanonical, err := appitempaging.RebaseCursor(next, boundary)
		if err != nil {
			return nil, err
		}
		if requestCanonical != nextCanonical {
			return nil, appwire.TranscriptItemCursorStale()
		}
	}
	if err := validateRemotePageCursor(next, candidates); err != nil {
		return nil, err
	}
	older := appitempaging.CandidatesBefore(candidates, before, len(candidates))
	if len(older) == 0 {
		return nil, appwire.TranscriptItemCursorStale()
	}
	return older, nil
}

// continueCompleteRemoteItemPage answers a continuation of a page the remote hub
// returned in full. No older remote page exists, so the retained candidate
// snapshot is re-served locally before the caller's boundary, exactly as the
// local daemon source does for a complete snapshot. The remote hub is not
// called; the same identity and snapshot keep further continuations answerable.
// Only the window's provably contiguous prefix is served: a boundary above an
// unobserved span would have to include items this source never fetched, and
// with the remote cursor exhausted the honest answer is a stale cursor rather
// than a page that silently omits the middle.
func continueCompleteRemoteItemPage(cursor string, state remoteItemPagingState, itemsView string, itemLimit int) (ItemCandidateResult, error) {
	before, err := appitempaging.DecodeCursor(cursor, state.identity)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	selected, hasOlder, err := appitempaging.SelectCandidatesForView(remoteContiguousPrefix(state), &before, itemLimit, itemsView)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	if len(selected) == 0 {
		return ItemCandidateResult{}, appwire.TranscriptItemCursorStale()
	}
	window := appitempaging.TranscriptItemWindow{Candidates: selected}
	if hasOlder {
		window.OlderCursor, err = appitempaging.EncodeCursor(state.identity, selected[0].Position)
		if err != nil {
			return ItemCandidateResult{}, err
		}
	}
	return ItemCandidateResult{Candidates: window, Identity: state.identity, Exhausted: !hasOlder, History: state.history}, nil
}

// remoteCandidatesUnsettled reports whether any candidate, or the turn it
// belongs to, was still running when it was last observed.
func remoteCandidatesUnsettled(candidates []appitempaging.TranscriptItemCandidate) bool {
	return slices.ContainsFunc(candidates, func(candidate appitempaging.TranscriptItemCandidate) bool {
		return appwire.IsActiveItemStatus(candidate.Item.Status) || appwire.IsActiveTurnStatus(candidate.Turn.Status)
	})
}

// refreshCompleteRemoteItemPage continues a complete window whose selected
// items were retained while they ran. No later page is bound to observe them
// again, so the remote hub is asked for the page before the same boundary, and
// the answer is folded into the window before the window serves it. The window
// stays complete. A host that is away, or that cannot answer, leaves retained
// to serve; only an answer that contradicts the window is refused as stale.
func (s *RemoteHubSource) refreshCompleteRemoteItemPage(
	ctx context.Context,
	key string,
	ref appwire.Ref,
	params appwire.ThreadTurnsListParams,
	state remoteItemPagingState,
	itemLimit int,
	retained ItemCandidateResult,
) (ItemCandidateResult, error) {
	before, err := appitempaging.DecodeCursor(params.Cursor, state.identity)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	client, err := s.clientForCall(ctx)
	if err != nil {
		return retained, ctx.Err()
	}
	remote := params
	remote.Ref = ref.String()
	remote.Cursor = ""
	remote.Before = &before
	remote.ItemLimit = clampLegacyItemLimit(client.Features(), itemLimit)
	page, native, history, err := s.remoteItemPage(ctx, client, remote)
	if err != nil {
		return retained, ctx.Err()
	}
	page = appitempaging.CandidatesBefore(page, before, len(page))
	if len(page) == 0 || validateRemotePageCursor(native, page) != nil {
		return retained, nil //nolint:nilerr // an unusable answer leaves the retained copy to serve
	}
	// The page is every item from its oldest to the boundary, and down to the
	// start of the thread when it names nothing older. A retained item it leaves
	// out was live state that history never recorded at that position.
	observed := make(map[appwire.ThreadItemPosition]bool, len(page))
	for _, candidate := range page {
		observed[candidate.Position] = true
	}
	current := make([]appitempaging.TranscriptItemCandidate, 0, len(state.candidates))
	for _, candidate := range state.candidates {
		covered := appitempaging.ComparePosition(candidate.Position, before) < 0 &&
			(native == "" || appitempaging.ComparePosition(candidate.Position, page[0].Position) >= 0)
		if !covered || observed[candidate.Position] {
			current = append(current, candidate)
		}
	}
	merged, compatible := remoteMergeCandidates(current, page)
	if !compatible {
		return ItemCandidateResult{}, appwire.TranscriptItemCursorStale()
	}
	state.candidates = merged
	state.spans = remoteItemSpansAfterObserving(merged, state.spans, page, &before)
	state.history = history
	// Serve no further than the page reached: an older item it did not confirm
	// is asked about by the continuation that reaches it.
	refreshed, err := continueCompleteRemoteItemPage(params.Cursor, state, params.ItemsView, min(itemLimit, len(page)))
	if err != nil {
		return retained, nil //nolint:nilerr // an answer that does not join the window leaves the retained copy to serve
	}
	// A refreshed window past the retention bound still answers this call; the
	// window already retained keeps every outstanding cursor alive.
	if !remoteRetainedCandidatesExceedBounds(merged) {
		s.itemPaging.put(key, state)
	}
	return refreshed, nil
}

// remoteContiguousPrefix returns the leading run of retained candidates the
// window observed without a hole: everything from the oldest retained candidate up
// to the upper edge of the observed run that holds it. It is the whole window
// while one run covers it, and a forward page the source could not prove abuts the
// retained window ends it at the last provably observed candidate below the
// unobserved stretch.
func remoteContiguousPrefix(state remoteItemPagingState) []appitempaging.TranscriptItemCandidate {
	if len(state.candidates) == 0 {
		return nil
	}
	index := remoteSpanContaining(state.spans, state.candidates[0].Position)
	if index < 0 {
		// No recorded run covers the oldest candidate, so the window holds no proof
		// of contiguity: serve that candidate alone rather than guess across it.
		return state.candidates[:1]
	}
	upper := state.spans[index].upper
	prefix := len(state.candidates)
	for position, candidate := range state.candidates {
		if appitempaging.ComparePosition(candidate.Position, upper) > 0 {
			prefix = position
			break
		}
	}
	return state.candidates[:prefix]
}

// remoteSpanContaining returns the index of the observed run covering position, or
// -1 when no recorded run does.
func remoteSpanContaining(spans []remoteItemSpan, position appwire.ThreadItemPosition) int {
	for index, span := range spans {
		if appitempaging.ComparePosition(span.lower, position) <= 0 && appitempaging.ComparePosition(position, span.upper) <= 0 {
			return index
		}
	}
	return -1
}

// remoteSpanContains reports whether an observed run covers position.
func remoteSpanContains(span remoteItemSpan, position appwire.ThreadItemPosition) bool {
	return appitempaging.ComparePosition(span.lower, position) <= 0 && appitempaging.ComparePosition(position, span.upper) <= 0
}

// remoteCandidateAt returns the window's candidate at position, if it holds one.
// The window is keyed by position, so at most one candidate can match.
func remoteCandidateAt(candidates []appitempaging.TranscriptItemCandidate, position appwire.ThreadItemPosition) (appitempaging.TranscriptItemCandidate, bool) {
	for _, candidate := range candidates {
		if candidate.Position == position {
			return candidate, true
		}
	}
	return appitempaging.TranscriptItemCandidate{}, false
}

// remoteItemPageHead returns the newest position of an item page, which is the
// last candidate of the strictly chronological window.
func remoteItemPageHead(candidates []appitempaging.TranscriptItemCandidate) (appwire.ThreadItemPosition, bool) {
	if len(candidates) == 0 {
		return appwire.ThreadItemPosition{}, false
	}
	return candidates[len(candidates)-1].Position, true
}

// remoteItemPageIdentity chooses the controller-owned identity for a fresh
// remote page. The incarnation is reused while the page's newest position is
// not older than the retained one AND the page does not contradict the retained
// window or provably skip items: an untouched or appended transcript keeps
// outstanding cursors valid, so a re-read between a page and a scroll no longer
// invalidates them. A forward page that may have skipped a span is accepted too
// — entry ordinals advance for logical groups with no visible items, so
// requiring the exact successor position would stale a live cursor on an
// ordinary append — and the skipped span is recorded so no local answer spans
// it. A page that starts before the retained head, or that re-reports an
// observed position with a different item, is a rewrite, so the incarnation
// rotates and outstanding cursors fail closed. The remote hub stays the
// authority for its own opaque cursor; this fence only stops the controller's
// cursor namespace from churning on every compatible read.
func (s *RemoteHubSource) remoteItemPageIdentity(key string, candidates []appitempaging.TranscriptItemCandidate) (appitempaging.CursorIdentity, appwire.ThreadItemPosition, bool) {
	head, hasHead := remoteItemPageHead(candidates)
	if !hasHead {
		return s.mintRemoteItemIdentity(key), appwire.ThreadItemPosition{}, false
	}
	if state, ok := s.itemPaging.peek(key); ok && state.hasHead && appitempaging.ComparePosition(head, state.head) >= 0 {
		if _, compatible := remoteMergeCandidates(state.candidates, candidates); compatible {
			return state.identity, head, true
		}
	}
	return s.mintRemoteItemIdentity(key), head, true
}

// remoteMergeCandidates folds a newly observed page into the retained window,
// keeping it chronological. It reports ok=false when a position observed before
// now carries a different fingerprint, i.e. the item at that position was
// replaced and the transcript rewritten under this incarnation, and when a
// forward page provably skips items: a fragment cut mid-turn leaves items
// between the two pages that were never returned. Items are keyed by position:
// an item-mode projection positions every item uniquely, and a replacement at an
// observed position must be recognized rather than silently appended at the same
// boundary.
//
// The same item observed again replaces the retained copy, because an item
// changes in place while it runs, and every item of a turn carries the newest
// facts observed for that turn. The higher version wins: a thread read is
// materialized before the paging lock is taken, so an observed page can be older
// than the window, and a live copy that history has not recorded has version 0.
// Equal versions, including those of a remote that sends none, are taken in the
// order they were observed.
//
// Whether a forward page that merely *may* have skipped items is contiguous is not
// decided here: the caller records the observed runs
// (remoteItemSpansAfterObserving), so a page that cannot be shown to abut the
// retained window starts a run of its own instead of rotating the incarnation.
// Contiguity is not provenance: the exact successor position of the retained newest
// item can be computed from positions alone, but a later entry is not evidence of a
// hole, because entry ordinals advance for logical groups that project no item at
// all. A backward page is not gated here: it is fetched through the retained remote
// cursor, which is the remote hub's own authority for the next older page.
func remoteMergeCandidates(retained, observed []appitempaging.TranscriptItemCandidate) ([]appitempaging.TranscriptItemCandidate, bool) {
	if len(observed) == 0 {
		return retained, true
	}
	if len(retained) == 0 {
		return append([]appitempaging.TranscriptItemCandidate(nil), observed...), true
	}
	byPosition := make(map[appwire.ThreadItemPosition]int, len(retained))
	for index, candidate := range retained {
		byPosition[candidate.Position] = index
	}
	merged := append([]appitempaging.TranscriptItemCandidate(nil), retained...)
	overlap := false
	for _, candidate := range observed {
		if index, ok := byPosition[candidate.Position]; ok {
			if transcriptItemFingerprint(merged[index]) != transcriptItemFingerprint(candidate) {
				return nil, false
			}
			overlap = true
			if candidate.Item.Version >= merged[index].Item.Version {
				merged[index] = candidate
			}
			continue
		}
		byPosition[candidate.Position] = len(merged)
		merged = append(merged, candidate)
	}
	if !overlap {
		retainedNewest := retained[len(retained)-1]
		observedOldest := observed[0]
		if appitempaging.ComparePosition(retainedNewest.Position, observedOldest.Position) < 0 &&
			remoteForwardMergeCutsItems(retainedNewest, observedOldest) {
			// Either fragment is cut mid-turn: items between the two pages exist and
			// were never returned, so the union cannot be served soundly.
			return nil, false
		}
	}
	turns := make(map[string]appitempaging.TranscriptItemCandidate)
	for _, page := range [][]appitempaging.TranscriptItemCandidate{retained, observed} {
		for _, candidate := range page {
			if newest, ok := turns[candidate.TurnID]; !ok || candidate.Turn.Version >= newest.Turn.Version {
				turns[candidate.TurnID] = candidate
			}
		}
	}
	for index := range merged {
		newest := turns[merged[index].TurnID]
		merged[index].Turn, merged[index].Model = newest.Turn, newest.Model
	}
	slices.SortFunc(merged, func(a, b appitempaging.TranscriptItemCandidate) int {
		return appitempaging.ComparePosition(a.Position, b.Position)
	})
	return merged, true
}

// remotePositionsAdjacent reports whether newer is the immediate dense
// positional successor of older. Under transcriptindex, Position.Item is a
// sparse content-part index, so positions alone can no longer prove every
// cross-entry or sparse within-entry append is contiguous; this remains a
// conservative guard across separate non-overlapping cursorless reads — when a
// later read cannot prove it abuts here, remoteItemSpansAfterObserving records
// it as the start of a new observed run rather than failing the read.
func remotePositionsAdjacent(older, newer appwire.ThreadItemPosition) bool {
	if older.Entry == newer.Entry {
		return newer.Item == older.Item+1
	}
	return newer.Entry == older.Entry+1 && newer.Item == 0
}

// remoteForwardMergeCutsItems reports whether merging a forward page across the
// retained window provably skips items. Either fragment can be cut mid-turn: the
// retained newest item's HasLaterItems says its turn continues after the retained
// window, and the observed oldest item's position within its turn (or its
// HasEarlierItems flag) says the page starts inside a turn. The position check is
// not redundant with the flag: a mixed-version remote that omits the flag still
// reports the position, and a page that starts mid-turn is a hole either way. A
// cross-entry page that starts its turn is not cut, because the entries between
// the two visible turns may be logical groups that projected no item at all.
func remoteForwardMergeCutsItems(older, newer appitempaging.TranscriptItemCandidate) bool {
	return older.HasLaterItems || newer.HasEarlierItems || newer.Position.Item != 0
}

// remoteItemSpansAfterObserving folds one observed page into the window's
// recorded runs.
//
// A remote page is internally contiguous — the hub returns consecutive visible
// items from its ordered sequence, and appitempaging.ValidateCandidates has
// verified strict positional order and unique keys (Position.Item is a sparse
// content-part index under transcriptindex, so gaps inside one entry are
// normal) — so the page contributes the run between its oldest and its newest
// item. That run is merged with every recorded run it is provably connected
// to, and runs it connects are merged with each other, so the recorded runs stay
// maximal. Connected means one of:
//
//   - the runs overlap, or the new run is exactly the successor position of the
//     recorded run's upper edge and that fragment is complete
//     (remotePositionsAdjacent plus HasLaterItems, the same proof
//     remoteMergeCandidates used for an abutting forward page);
//   - the recorded run covers the boundary the page was fetched from, because a
//     page returned for a retained remote cursor is the next older page in the
//     remote's own sequence, and nothing lies between them whether or not the
//     positions are adjacent. This is the evidence a position-only rule cannot
//     see, and it is what lets a run a forward append left be filled piecewise by
//     the continuations that walk the remote cursor down to the retained window.
//
// Runs that connect to none of these stay separate: the stretch between them was
// never observed, so no locally served answer may cross it.
func remoteItemSpansAfterObserving(
	window []appitempaging.TranscriptItemCandidate,
	spans []remoteItemSpan,
	observed []appitempaging.TranscriptItemCandidate,
	from *appwire.ThreadItemPosition,
) []remoteItemSpan {
	if len(observed) == 0 {
		return spans
	}
	frontier := remoteItemSpan{lower: observed[0].Position, upper: observed[len(observed)-1].Position}
	remaining := append([]remoteItemSpan(nil), spans...)
	for joined := true; joined; {
		joined = false
		kept := remaining[:0]
		for _, span := range remaining {
			if !remoteItemSpanJoins(window, frontier, span, from) {
				kept = append(kept, span)
				continue
			}
			frontier = remoteItemSpanUnion(frontier, span)
			joined = true
		}
		remaining = kept
	}
	merged := make([]remoteItemSpan, 0, len(remaining)+1)
	inserted := false
	for _, span := range remaining {
		if !inserted && appitempaging.ComparePosition(frontier.upper, span.lower) < 0 {
			merged = append(merged, frontier)
			inserted = true
		}
		merged = append(merged, span)
	}
	if !inserted {
		merged = append(merged, frontier)
	}
	return merged
}

// remoteItemSpanJoins reports whether an observed run and a recorded run are
// provably one contiguous stretch of the remote transcript. The window supplies
// the fragment-completeness flags the position-adjacency proof needs.
func remoteItemSpanJoins(
	window []appitempaging.TranscriptItemCandidate,
	run, span remoteItemSpan,
	from *appwire.ThreadItemPosition,
) bool {
	if from != nil && remoteSpanContains(span, *from) {
		return true
	}
	older, newer := run, span
	if appitempaging.ComparePosition(span.upper, run.lower) < 0 {
		older, newer = span, run
	}
	if appitempaging.ComparePosition(older.upper, newer.lower) >= 0 {
		return true
	}
	if !remotePositionsAdjacent(older.upper, newer.lower) {
		return false
	}
	candidate, ok := remoteCandidateAt(window, older.upper)
	return ok && !candidate.HasLaterItems
}

// remoteItemSpanUnion returns the smallest run covering both.
func remoteItemSpanUnion(left, right remoteItemSpan) remoteItemSpan {
	lower, upper := left.lower, left.upper
	if appitempaging.ComparePosition(right.lower, lower) < 0 {
		lower = right.lower
	}
	if appitempaging.ComparePosition(right.upper, upper) > 0 {
		upper = right.upper
	}
	return remoteItemSpan{lower: lower, upper: upper}
}

// remoteItemSpansForCandidates returns the single run a window of candidates
// covers when that window is one page, or the trimmed suffix of one page: its
// positions are strictly increasing and uniquely keyed
// (appitempaging.ValidateCandidates), and the page carried every visible item
// between its oldest and newest position.
func remoteItemSpansForCandidates(candidates []appitempaging.TranscriptItemCandidate) []remoteItemSpan {
	if len(candidates) == 0 {
		return nil
	}
	return []remoteItemSpan{{lower: candidates[0].Position, upper: candidates[len(candidates)-1].Position}}
}

// remoteRetainedCandidatesExceedBounds reports whether a merged retained window
// exceeds either retention bound, so the caller rotates the incarnation instead
// of accumulating an unbounded window.
func remoteRetainedCandidatesExceedBounds(candidates []appitempaging.TranscriptItemCandidate) bool {
	return len(candidates) > remoteItemPagingCandidateCapacity || remoteItemCandidatesBytes(candidates) > remoteItemPagingByteCapacity
}

// remoteItemCandidatesBytes measures the retained window's transcript payload so
// its memory can be bounded by bytes as well as by item count.
//
// The measurement walks the retained value itself instead of listing the fields it
// expects: every string, byte slice and map entry reachable from a candidate
// contributes its own length, so a variable-length field added to ThreadItem,
// InputItem, OutputImage, or Turn is counted as soon as it exists and no list here
// can fall behind. The hand-written sum this replaces counted only the payload
// fields its author remembered — ThreadItem.ID, ToolName, CallID, Source,
// SteeringKind, ClientMutationID and every field of the candidate's turn were
// invisible to it — so a remote page could retain megabytes per item while the
// estimate saw almost nothing.
//
// The one field not counted is the turn's item slice (appwire.Turn.Items): a page's
// candidates share that slice, its elements' payload is already counted through each
// candidate's own Item, and counting it per candidate would multiply a page's payload
// by its item count and rotate windows that fit the bound.
func remoteItemCandidatesBytes(candidates []appitempaging.TranscriptItemCandidate) int {
	total := 0
	for _, candidate := range candidates {
		total += remoteItemCandidateBytes(candidate)
	}
	return total
}

// remoteItemCandidateBytes measures one candidate's retained payload, including its
// turn's own fields and nested image payloads and metadata.
func remoteItemCandidateBytes(candidate appitempaging.TranscriptItemCandidate) int {
	return remoteRetainedPayloadBytes(reflect.ValueOf(candidate))
}

// remoteTurnType is the turn whose item slice remoteRetainedPayloadBytes leaves out
// of the measurement (see remoteItemCandidatesBytes).
var remoteTurnType = reflect.TypeFor[appwire.Turn]()

// remoteRetainedPayloadBytes sums the variable-length payload held by one retained
// value and everything reachable from it. Fixed-size fields (counts, flags, pointers,
// struct headers) contribute nothing: the candidate-count bound already caps that
// part of a window, while the byte bound exists to cap the unbounded part.
func remoteRetainedPayloadBytes(value reflect.Value) int {
	switch value.Kind() {
	case reflect.Pointer, reflect.Interface:
		if value.IsNil() {
			return 0
		}
		return remoteRetainedPayloadBytes(value.Elem())
	case reflect.String:
		return value.Len()
	case reflect.Slice:
		if value.IsNil() {
			return 0
		}
		if value.Type().Elem().Kind() == reflect.Uint8 {
			// A byte slice (json.RawMessage included) holds its bytes directly.
			return value.Len()
		}
		total := 0
		for index := 0; index < value.Len(); index++ {
			total += remoteRetainedPayloadBytes(value.Index(index))
		}
		return total
	case reflect.Array:
		total := 0
		for index := 0; index < value.Len(); index++ {
			total += remoteRetainedPayloadBytes(value.Index(index))
		}
		return total
	case reflect.Map:
		total := 0
		for entry := value.MapRange(); entry.Next(); {
			total += remoteRetainedPayloadBytes(entry.Key()) + remoteRetainedPayloadBytes(entry.Value())
		}
		return total
	case reflect.Struct:
		total := 0
		turn := value.Type() == remoteTurnType
		for field, fieldValue := range value.Fields() {
			if turn && field.Name == "Items" {
				continue
			}
			total += remoteRetainedPayloadBytes(fieldValue)
		}
		return total
	default:
		return 0
	}
}

// remoteTrimCandidatesToBound returns the newest suffix of candidates that fits
// remoteItemPagingCandidateCapacity and remoteItemPagingByteCapacity. The newest
// candidate is always kept even when it alone exceeds the byte budget, mirroring
// the packer's rule of retaining the nearest item past its soft result limit, so
// an oversized item cannot empty the window. Without this, a single page that
// exceeds the bound would be retained wholesale and the documented window bound
// would not hold.
func remoteTrimCandidatesToBound(candidates []appitempaging.TranscriptItemCandidate) []appitempaging.TranscriptItemCandidate {
	if !remoteRetainedCandidatesExceedBounds(candidates) {
		return candidates
	}
	start := len(candidates) - 1
	bytes := 0
	for start >= 0 {
		size := remoteItemCandidateBytes(candidates[start])
		if start < len(candidates)-1 {
			if len(candidates)-start > remoteItemPagingCandidateCapacity || bytes+size > remoteItemPagingByteCapacity {
				break
			}
		}
		bytes += size
		start--
	}
	return candidates[start+1:]
}

// recordRemoteItemPage builds the controller window for one remote page and
// retains the remote cursor behind the controller identity. from is the boundary
// a continuation page was fetched from through the retained remote cursor, and nil
// for a page fetched on its own (a fresh page or a materialized read); it is the
// traversal evidence remoteItemSpansAfterObserving uses to continue an observed
// run.
func (s *RemoteHubSource) recordRemoteItemPage(
	key string,
	identity appitempaging.CursorIdentity,
	candidates []appitempaging.TranscriptItemCandidate,
	native string,
	history HistoryIdentity,
	head appwire.ThreadItemPosition,
	hasHead bool,
	from *appwire.ThreadItemPosition,
) (ItemCandidateResult, error) {
	retained := []appitempaging.TranscriptItemCandidate(nil)
	spans := []remoteItemSpan(nil)
	if previous, ok := s.itemPaging.peek(key); ok && previous.identity == identity {
		retained = previous.candidates
		spans = previous.spans
	}
	windowCandidates := candidates
	merged, compatible := remoteMergeCandidates(retained, candidates)
	if !compatible || remoteRetainedCandidatesExceedBounds(merged) {
		// The fresh page contradicts the retained window, or the union would
		// exceed the retained bound, so the accumulated history cannot be served
		// soundly: rotate the incarnation and retain only this page, trimmed to
		// the newest candidates that fit the bound when the page alone exceeds it.
		// The cursor minted below stays live while its boundary is retained;
		// boundaries older than the bounded window fail closed as stale rather
		// than being answered from a truncated history.
		identity = s.mintRemoteItemIdentity(key)
		merged = append([]appitempaging.TranscriptItemCandidate(nil), remoteTrimCandidatesToBound(candidates)...)
		head, hasHead = remoteItemPageHead(merged)
		// The retained state is the trimmed suffix, so the window handed back and
		// the cursor minted from it must both name positions that suffix holds.
		// Returning the untrimmed page with a cursor at its oldest item would mint
		// a continuation the retained window cannot validate, so the first
		// continuation would fail ValidateCursorBoundary as stale.
		windowCandidates = merged
		// The retained window is one page, or the suffix of one, so it is a single
		// observed run.
		spans = remoteItemSpansForCandidates(merged)
	} else {
		spans = remoteItemSpansAfterObserving(merged, spans, candidates, from)
	}
	window := appitempaging.TranscriptItemWindow{Candidates: windowCandidates}
	state := remoteItemPagingState{identity: identity, native: native, candidates: merged, spans: spans, complete: native == "", head: head, hasHead: hasHead, history: history}
	if native == "" {
		// The identity is returned even when the page is complete: packing can
		// still drop the oldest item for size and needs an identity to mint a
		// continuation cursor from, exactly as the local-daemon source does. The
		// merged window is retained so that continuation, and every boundary
		// observed under this identity below any unobserved span, can be served
		// locally.
		s.itemPaging.put(key, state)
		return ItemCandidateResult{Candidates: window, Identity: identity, Exhausted: true, History: history}, nil
	}
	if len(windowCandidates) == 0 {
		return ItemCandidateResult{}, appwire.TranscriptItemCursorStale()
	}
	cursor, err := appitempaging.EncodeCursor(identity, windowCandidates[0].Position)
	if err != nil {
		return ItemCandidateResult{}, err
	}
	window.OlderCursor = cursor
	s.itemPaging.put(key, state)
	return ItemCandidateResult{Candidates: window, Identity: identity, Exhausted: false, History: history}, nil
}

func (s *RemoteHubSource) mintRemoteItemIdentity(key string) appitempaging.CursorIdentity {
	return appitempaging.CursorIdentity{
		ThreadRef:         key,
		Incarnation:       fmt.Sprintf("remote-hub-incarnation-%d", remoteHubItemIncarnationSequence.Add(1)),
		ProjectionVersion: remoteHubItemCursorProjectionVersion,
	}
}

// recordRemoteBeforePage joins a cursorless-before page to the retained window
// (#3176). The page is the continuation below the boundary the client named, so
// it is recorded exactly as a cursor-fetched continuation is, with
// from=&before so the page's observed run joins any recorded run that covers
// the boundary: the retained identity is kept whenever the page merges without
// contradiction, so other viewers' cursors survive, and only a real rewrite
// rotates it.
//
// Two edges the cursor path does not meet are handled here. The page is clipped
// to strictly older than before, so an inclusive remote cannot have the boundary
// item retained or served as older; but the contradiction check runs on the
// unclipped page first, so a boundary item re-reported with changed contents is
// still seen as the rewrite it is. And a page whose boundary is not covered by a
// retained run starts a run of its own: its own exhaustion says nothing about the
// region between it and the retained window, so it must not overwrite the
// retained continuation cursor or claim the window reached the thread's bottom.
func (s *RemoteHubSource) recordRemoteBeforePage(
	key string,
	before appwire.ThreadItemPosition,
	page []appitempaging.TranscriptItemCandidate,
	native string,
	history HistoryIdentity,
) (ItemCandidateResult, error) {
	state, hasState := s.itemPaging.peek(key)
	compatible := true
	if hasState {
		_, compatible = remoteMergeCandidates(state.candidates, page)
	}
	if len(page) == 0 {
		// Nothing precedes the boundary: an empty page, answered exhausted. It
		// carries no continuation, so the retained state — and the cursor other
		// viewers hold into it — is left exactly as it was.
		if err := validateRemotePageCursor(native, page); err != nil {
			return ItemCandidateResult{}, err
		}
		if hasState {
			return ItemCandidateResult{Identity: state.identity, Exhausted: true, History: history}, nil
		}
		return ItemCandidateResult{Identity: s.mintRemoteItemIdentity(key), Exhausted: true, History: history}, nil
	}
	older := appitempaging.CandidatesBefore(page, before, len(page))
	if len(older) == 0 {
		// Only the boundary item came back. Nothing is served, but a contradiction
		// on that item is still a rewrite under the retained identity: rotate so
		// cursors that pinned the replaced history fail closed.
		if hasState && !compatible {
			s.itemPaging.put(key, remoteItemPagingState{identity: s.mintRemoteItemIdentity(key)})
		}
		return ItemCandidateResult{}, appwire.TranscriptItemCursorStale()
	}
	if err := validateRemotePageCursor(native, older); err != nil {
		return ItemCandidateResult{}, err
	}
	if hasState && compatible {
		if remoteSpanContaining(state.spans, before) < 0 && native == "" {
			// The page starts a run of its own and is exhausted on its own; its
			// emptiness says nothing about the region between it and the retained
			// window. Keep the retained cursor cached for the window it belongs to,
			// but answer this page exhausted: nothing continues below it.
			result, err := s.recordRemoteItemPage(key, state.identity, older, state.native, history, state.head, state.hasHead, &before)
			if err != nil {
				return ItemCandidateResult{}, err
			}
			result.Exhausted = true
			result.Candidates.OlderCursor = ""
			return result, nil
		}
		return s.recordRemoteItemPage(key, state.identity, older, native, history, state.head, state.hasHead, &before)
	}
	identity := s.mintRemoteItemIdentity(key)
	head, hasHead := remoteItemPageHead(older)
	return s.recordRemoteItemPage(key, identity, older, native, history, head, hasHead, &before)
}

// remoteCursorlessBeforeRefusal maps a remote hub's refusal of a cursorless
// before back to the refusal a cursorless before got before this source could
// forward one. A hub older than the before field decodes the request without
// it, so its cursor is empty: it refuses because a cursor or before is
// required, or, under strict decoding, because the before field is unknown.
// Only those two shapes are rewritten; any other failure — including a newer
// hub's unrelated invalid-params refusal — passes through unchanged, so this
// rewrite never masks a real error.
//
// Matching on message text is deliberate. Both shapes are the frozen wording of
// remote hubs that predate the before field (#3283): the InvalidParams text from
// appwire.ValidateThreadTurnsListParams and the JSON decoder's
// `unknown field "before"`. A current hub understands before and never sends
// either refusal for it, so a structured error code could not reach this path.
func remoteCursorlessBeforeRefusal(params appwire.ThreadTurnsListParams, err error) error {
	if params.Before == nil {
		return err
	}
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams {
		return err
	}
	missingCursor := strings.Contains(wireErr.Message, "cursor or before is required")
	unknownField := strings.Contains(wireErr.Message, `unknown field "before"`)
	if !missingCursor && !unknownField {
		return err
	}
	return appwire.InvalidParams("before without a cursor is not supported for a thread on another host")
}

// AdminCall forwards one hub-scoped admin RPC to this remote host's hub over
// the shared per-host client and returns that method's own result verbatim
// (component 07a). It translates nothing: the caller has already decided the
// method is one the proxy may forward, and the answer is the remote hub's
// answer, not a re-shaped one.
//
// The client is resolved per call, so a component-04 reconnect that swaps the
// underlying client is picked up automatically. Errors are mapped exactly as on
// the other forwarding paths: an application-level WireError keeps its semantic
// code and message (a launch credential-env refusal or an auth Codex/gcp-adc
// refusal reaches the browser unchanged), while a transport-level failure
// (dial, EOF, reset, timeout) becomes SessionUnavailable so the browser sees
// CodeUnavailable/auto-resume rather than an InternalError, and so it matches
// the pre-call offline refusal. A caller can still tell the two apart: a remote
// refusal keeps its own code, a dead channel is SessionUnavailable.
//
// This mapping is right for the read-only methods on the proxy's allow-list.
// A forwarded method that mutates the host uses AdminMutationCall instead,
// whose lost-response mapping reports the mutation outcome as unknown.
func (s *RemoteHubSource) AdminCall(ctx context.Context, method string, params json.RawMessage, out *json.RawMessage) error {
	if err := ctx.Err(); err != nil {
		return s.mapCallError(err)
	}
	client, err := s.resolveClient(ctx)
	if err != nil {
		// Resolving the client is non-dialing (the attached-only lookup), so a
		// failure here means either the host has no live channel — reported as a
		// SessionUnavailable the auto-resume gate can act on — or the caller's own
		// context ended. This is the connect mapper, matching call and
		// mutationCall.
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return s.mapConnectError(err)
	}
	if err := client.Request(ctx, method, params, out); err != nil {
		return s.mapCallError(err)
	}
	return nil
}

// AdminMutationCall forwards one allow-listed hub-scoped admin RPC that is a
// non-idempotent mutation (component 07a). It is AdminCall's mutating twin: the
// request/response path is identical, and the remote's own result or semantic
// refusal is returned verbatim, but a lost response is mapped differently.
//
// A transport failure on a forwarded mutation cannot be told apart from one
// where the remote applied the change and only the answer was lost. Reporting
// that as SessionUnavailable — AdminCall's mapping, correct for the read-only
// methods — would invite exactly the blind retry that is unsafe for an
// operation with no idempotency key: a retried instance/create makes a second
// instance and a retried plugin/install a second install. The loss therefore
// becomes ErrorMutationOutcomeUnknown with RetryDispositionBlocked, so the
// caller is told the outcome is unknown and is not told to retry automatically.
//
// It mirrors mutationCall's remoteHubMutationCallError except for that
// disposition. A forwarded thread mutation carries a clientMutationId the
// remote dedups on, so the appwire retry-safe-mutation model can call its
// transport loss "automatic"; an admin forward carries no such id
// (HostRequestParams has none) and no admin method dedups, so the same loss is
// "blocked". A semantic WireError keeps its code and message, exactly as on
// AdminCall.
//
// Only a failure of client.Request is a possible lost response. A failure to
// acquire the client — the host is offline, the attach is refused, the dial
// fails — happens before any request frame is sent, so the mutation provably
// did not reach the host and the outcome is not unknown. That failure maps
// through mapCallError exactly as on AdminCall (SessionUnavailable for a dead
// channel), which is a safe retry; reporting it as outcome-unknown/blocked
// would discourage a retry that cannot double-apply anything.
//
// The caller's own context ending while the call is in flight is reported the
// same blocked way (round seven). The browser disconnecting cancels the RPC
// handler's context, and appwire.Client reports that identically whether it
// stopped the frame write (StreamTransport.Send's own ctx check,
// appwire/stream_transport.go) or the response wait after the frame went out
// (Client.request's select on ctx.Done(), appwire/client.go). Nothing in the
// client's API distinguishes those two once the frame has been dispatched, so
// the post-send reading — the response was lost, the host may have applied the
// change — is the only safe one: the raw cancellation this used to return reads
// as "nothing happened, retry", which duplicates a forwarded instance/create or
// plugin/install whenever the frame did reach the host. The pre-call ctx check
// inside the call stays, because a context already canceled before the request
// is handed to the client cannot have sent anything.
//
// The client does distinguish one earlier window (round eight): a context that
// has already ended when the request reaches the point where its frame would be
// written — typically queued behind another writer on the client's single write
// slot, since a controller browser can have two admin RPCs in flight on one
// host at once — comes back as appwire.RequestNotSentError, which proves nothing
// was transmitted, and since round nine it does so as soon as the context ends
// rather than waiting for the writer ahead of it. That case maps exactly as the
// pre-call check above does: a raw caller context error (cancellation or
// expired deadline — both stay raw, as they do on every other path), and never
// outcome-unknown, because a mutation that never reached the host cannot have
// been applied and blocking its retry is simply wrong. Only from dispatch onward
// does the ambiguous in-flight reading apply.
func (s *RemoteHubSource) AdminMutationCall(ctx context.Context, method string, params json.RawMessage, out *json.RawMessage) error {
	if err := ctx.Err(); err != nil {
		// Provably not sent: this runs before the request is handed to the
		// client, so the caller's context ending maps exactly as AdminCall maps
		// it (a raw cancellation or expired deadline), which is a safe retry.
		return s.mapCallError(err)
	}
	client, err := s.resolveClient(ctx)
	if err != nil {
		// Resolving the client never dials, so a failure here never reached the
		// wire: it keeps the same safe-retry mapping as the pre-call check (a raw
		// caller cancellation or deadline), and an unattached host classifies
		// through the connect mapper as SessionUnavailable, exactly as call and
		// mutationCall do.
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return s.mapConnectError(err)
	}
	if err := client.Request(ctx, method, params, out); err != nil {
		return s.remoteHubAdminMutationCallError(err)
	}
	return nil
}

// remoteHubAdminMutationCallError turns a transport-level loss on a forwarded
// admin mutation into an explicit outcome-unknown error.
//
// Four shapes reach it. A pre-send failure the client proved never reached the
// transport (appwire.RequestNotSentError — the caller's context ended while the
// request was queued on the client's write slot) is not a lost response at all,
// so it maps exactly as the pre-call context check does: a raw cancellation or
// expired deadline, both safe retries. A context end
// the in-flight call observed (the caller's cancellation or deadline) is the
// ambiguous case described on AdminMutationCall: it becomes
// outcome-unknown/blocked directly, so the classification no longer depends on
// mapCallError turning a deadline into SessionUnavailable and the
// unavailability re-label below catching it. A delivered wire refusal keeps its
// own code, message and data, regardless of the data's Go representation. Check
// its original provenance before mapCallError replaces a transport failure with
// an ordinary SessionUnavailable WireError. Everything else is mapped by
// mapCallError, and only an unavailability it produced is re-labelled: that
// mapping stays deliberately narrow because mapCallError's other outcomes are
// not lost responses.
func (s *RemoteHubSource) remoteHubAdminMutationCallError(err error) error {
	if _, notSent := errors.AsType[appwire.RequestNotSentError](err); notSent {
		// Provably not transmitted, so the mutation provably did not happen:
		// report it the way the pre-call context check reports an unsent call
		// rather than as an unknown outcome that blocks a safe retry.
		return s.mapCallError(err)
	}
	if _, delivered := errors.AsType[appwire.WireError](err); delivered && !appwire.IsTransportFailure(err) {
		return err
	}
	if callerContextEnded(err) {
		return s.hubAdminMutationOutcomeUnknown(
			"mutation outcome is unknown after the caller's context ended while the remote hub call was in flight")
	}
	mapped := s.mapCallError(err)
	wire, ok := errors.AsType[appwire.WireError](mapped)
	if !ok || wire.Code != appwire.CodeUnavailable {
		return mapped
	}
	return s.hubAdminMutationOutcomeUnknown("mutation outcome is unknown after remote hub response loss")
}

// callerContextEnded reports whether err is the caller's own context ending
// while the call was in flight, as appwire.Client reports it: a bare
// context.Canceled or context.DeadlineExceeded. A remote's own refusal is a
// WireError and never reaches this test — remoteHubAdminMutationCallError
// checks that first — so a semantic error keeps its code and message.
func callerContextEnded(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// hubAdminMutationOutcomeUnknown builds the blocked-retry error every lost
// forwarded admin mutation is reported as. The message names the host (the id
// is the source's identity in the controller's registry) and the reason, so an
// operator reading a hub log can tell a lost response from a caller-side
// context end.
func (s *RemoteHubSource) hubAdminMutationOutcomeUnknown(reason string) appwire.WireError {
	return mutationOutcomeUnknown(reason+": "+s.id, "", appwire.RetryDispositionBlocked)
}

// remoteHubHostSubscription is one host-level notification consumer, e.g. the
// component-07a remote-admin fan-out.
//
// Two channels with one writer each, mirroring remoteHubSubscription. in is
// written only by the owning client's drainLoop and is NEVER closed, so a
// delivery can never panic on a closed channel, and a full buffer drops rather
// than blocking the shared drain. out is written and closed only by the
// subscription's pump goroutine, so it is out's sole owner: the pump closes it
// on context end or on client teardown, which is what makes the returned
// channel's documented closure contract hold on every path. done is closed by
// the pump on exit so a publisher can skip a subscription whose pump is already
// gone. clientDone is closed by the owning client's drainLoop when that client
// is torn down, which unblocks a pump parked on a full out and ends the
// subscription even though in is never closed.
type remoteHubHostSubscription struct {
	client     *appwire.Client
	in         chan appwire.Notification
	out        chan appwire.Notification
	done       chan struct{}
	clientDone chan struct{}
}

// SubscribeHostNotifications registers a consumer for this remote hub's
// host-level notifications: every notification the shared client delivers —
// including the config broadcasts (evener/auth/updated and friends) that carry
// no thread route and are therefore dropped by thread routing.
//
// Registration starts the client's drain, so an admin-only consumer with no
// thread subscribers still receives notifications. The returned channel is
// closed when ctx ends or when the client's notification stream ends (a
// reconnect or a dead channel), so the caller re-subscribes and binds whatever
// client the connector returns next. Each call runs one pump goroutine for
// exactly the subscription's lifetime; it exits on either termination path, so
// a reconnecting host never accumulates one goroutine per reconnect.
//
// This is deliberately not a second reader of Client.Notifications(): that
// channel already has exactly one consumer (drainLoop), and a second reader
// would race it and silently split the stream.
func (s *RemoteHubSource) SubscribeHostNotifications(ctx context.Context) (<-chan appwire.Notification, error) {
	client, err := s.resolveClient(ctx)
	if err != nil {
		return nil, s.mapCallError(err)
	}
	sub := &remoteHubHostSubscription{
		client:     client,
		in:         make(chan appwire.Notification, remoteHubSubBuffer),
		out:        make(chan appwire.Notification, remoteHubSubBuffer),
		done:       make(chan struct{}),
		clientDone: make(chan struct{}),
	}
	s.subMu.Lock()
	s.hostSubs[sub] = struct{}{}
	s.ensureDrainLocked(client)
	s.subMu.Unlock()
	go s.pumpHostSubscription(ctx, sub)
	return sub.out, nil
}

// HostNotificationSubscribers reports how many host-level notification
// consumers are attached to this source right now. A subscription is counted
// from registration until its pump exits — on its own context ending or on the
// owning client's teardown — so the count is the observable form of "a consumer
// like the component-07a fan-out is still subscribed". A server-lifecycle test
// uses it to prove a shut-down hub released its fan-out's subscription, the
// same way SubscriberCount exposes thread subscriptions on the RPC server.
func (s *RemoteHubSource) HostNotificationSubscribers() int {
	s.subMu.Lock()
	defer s.subMu.Unlock()
	return len(s.hostSubs)
}

// publishHostNotification delivers one remote notification to every host-level
// consumer owned by client. It runs on that client's drain goroutine only, so it
// is the sole writer of each of its subscriptions' in channels; in is never
// closed, so no send can race a close, and no notification from one client
// connection can reach a subscription owned by another.
//
// Delivery is non-blocking: a full consumer buffer drops the notification and
// counts it. Unlike thread routing — where a dropped turn/completed is the
// failure this component exists to prevent — a dropped config broadcast only
// leaves a settings pane stale until its next refresh, whereas blocking here
// would stall the shared drain and therefore every thread notification for the
// same client. A healthy consumer's pump keeps reading in, so drops are the
// exception rather than the rule.
//
// The filter is applied before the matching subscriptions are snapshotted, so a
// notification the filter rejects — the high-frequency thread/streaming
// families that are the overwhelming majority of traffic on this goroutine —
// costs a lock and a method comparison and builds no slice. Only a notification
// the filter accepts pays for the snapshot.
func (s *RemoteHubSource) publishHostNotification(client *appwire.Client, notification appwire.Notification) {
	s.subMu.Lock()
	filter := s.hostFilter
	if filter != nil && !filter(notification.Method) {
		s.subMu.Unlock()
		return
	}
	subs := make([]*remoteHubHostSubscription, 0, len(s.hostSubs))
	for sub := range s.hostSubs {
		if sub.client == client {
			subs = append(subs, sub)
		}
	}
	s.subMu.Unlock()
	for _, sub := range subs {
		select {
		case sub.in <- notification:
		case <-sub.done:
		default:
			s.hostNotifyDropped.Add(1)
		}
	}
}

// pumpHostSubscription owns sub.out and sub.done: it is out's only sender and
// only closer, so the returned channel closes on every termination path — its
// context ending or the owning client being torn down. The clientDone case in
// the out send is what makes the second path reachable even when a full out
// would otherwise park the pump.
func (s *RemoteHubSource) pumpHostSubscription(ctx context.Context, sub *remoteHubHostSubscription) {
	defer close(sub.out)
	defer close(sub.done)
	defer s.unregisterHostSubscription(sub)
	for {
		select {
		case <-ctx.Done():
			return
		case <-sub.clientDone:
			return
		case notification := <-sub.in:
			select {
			case sub.out <- notification:
			case <-ctx.Done():
				return
			case <-sub.clientDone:
				return
			}
		}
	}
}

// unregisterHostSubscription removes sub from the routing table. It is safe to
// call after drainLoop has already removed it on client teardown.
func (s *RemoteHubSource) unregisterHostSubscription(sub *remoteHubHostSubscription) {
	s.subMu.Lock()
	delete(s.hostSubs, sub)
	s.subMu.Unlock()
}

// HostFacts combines the connection's captured handshake metadata with host
// platform facts. The connection manager produces it without reinitializing.
type HostFacts struct {
	ProtocolVersion string
	HubVersion      string
	OS, Arch        string
	Features        appwire.FeatureSet
}

// FetchHTMLDisplay asks the session's owner for a recorded snapshot, never a workspace path.
func (s *RemoteHubSource) FetchHTMLDisplay(ctx context.Context, params appwire.HTMLDisplayReadParams) (appwire.HTMLDisplayReadResponse, error) {
	var out appwire.HTMLDisplayReadResponse
	err := s.call(ctx, appwire.MethodEvenerHTMLDisplayRead, params, &out)
	return out, err
}
