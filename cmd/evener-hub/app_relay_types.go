package hub

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/apptranscript"
)

type relayNavigationTarget struct {
	ref, threadID, sessionID string
}

type hubRelayHandle struct {
	navigationWake chan relayNavigationTarget

	ready         chan struct{}
	err           error
	ctx           context.Context
	cancel        context.CancelFunc
	established   bool
	lease         appsource.RelaySessionRoutePublicationLease
	closeOnce     sync.Once
	canonical     appwire.Ref
	done          chan struct{}
	initializing  bool
	stopping      bool
	removed       bool
	relayKeys     map[string]*relayKeyState
	pendingKeys   map[string]*relayKeyState
	pendingStates map[*relayKeyState]struct{}
	routes        map[string]*relayKeyState
	// commandOwners includes commands whose relay-key generation was remapped
	// while they were in flight, so the displaced handle cannot close early.
	commandOwners int
	// pendingRoutes counts executing reads until their authoritative routing
	// is published. Queued commands and downstream handoffs are not discovery.
	pendingRoutes int
	routeChanged  chan struct{}
	// frames counts the frames a relay of a non-atomic source has sent to its
	// relay key's subscribers.
	frames uint64
}

// relayReadStart is what a relay key had sent when a non-atomic read of its
// thread began. A reader that registers only after the answer has missed every
// frame sent since. nil means there is no such reader: the caller's connection
// received the frames throughout.
type relayReadStart struct {
	handle *hubRelayHandle
	frames uint64
}

// missedFrames reports whether handle sent anything after the read began. A
// relay that replaced the one the read began under counts from its own start,
// whose first frame asks for a re-read. The caller holds the relay's mu.
func (s *relayReadStart) missedFrames(handle *hubRelayHandle) bool {
	if s == nil {
		return false
	}
	if handle != s.handle {
		return handle.frames != 0
	}
	return handle.frames != s.frames
}

type relayKeyState struct {
	commands        int
	generation      uint64
	relayKey        string
	thread          appwire.Thread
	argsByCallID    map[string]string
	routingKeys     map[string]struct{}
	stopRequested   bool
	retiring        bool
	removeOnDrain   bool
	retireOwner     *relayKeyState
	publications    int
	publicationDone chan struct{}
	done            chan struct{}
}

type hubThreadReadResult struct {
	// relayKey is the acquired delivery owner, not the response's session ID.
	relayKey     string
	lifecycleKey string
	response     appwire.ThreadReadResponse
	handoff      appsource.RelayHandoff
	release      func()
	once         sync.Once
}

func (r *hubThreadReadResult) finish(commit bool) bool {
	if r == nil || r.handoff == nil {
		return false
	}
	finished := false
	r.once.Do(func() {
		if commit {
			finished = r.handoff.Commit()
		} else {
			finished = r.handoff.Abort()
		}
		if r.release != nil {
			r.release()
		}
	})
	return finished
}

type hubRelaySubscriptionResult struct {
	notifications <-chan appwire.Notification
	err           error
}

type relayRetryClock interface {
	Wait(context.Context, time.Duration) error
}

type relayTimerClock struct{}

type relayRetryClockFunc func(context.Context, time.Duration) error

func newRelayRetryClock() relayRetryClock {
	return relayTimerClock{}
}

func (f relayRetryClockFunc) Wait(ctx context.Context, delay time.Duration) error {
	return f(ctx, delay)
}

func (relayTimerClock) Wait(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// hubRelayIdleInterval is the backstop for retiring an idle relay: prompt
// retirement rides the subscription registry's departure signal, whose
// close announces every removal. A departure the fanout consumes while its
// route still holds a command is spent — the closed channel is re-read as a
// fresh open one, and nothing re-announces a departure that already
// happened — so this poll is the recovery for that ordering, and for any
// removal path that never fires the signal. Polling it tightly instead of
// waiting cost every relay handle and supervisor a wake per second under
// the hub-wide relay mutex, so the backstop stays generous: a busy-consumed
// departure costs at most one interval of lingering, not a second-by-second
// tax on every relay.
var hubRelayIdleInterval = 30 * time.Second

// hubRelayPendingDeliveryLimit bounds unresolved targeted frames per canonical
// listener. At the limit the listener applies upstream backpressure; it never
// acknowledges speculatively or allocates a worker per attacker-chosen target.
const hubRelayPendingDeliveryLimit = 64

// hubTransientOwnershipBudget bounds how long a path without a request
// context of its own waits for a session alias that a deletion or a
// long-running Resume may hold: long enough for transient ownership to
// resolve, bounded so the caller cannot be parked indefinitely.
const hubTransientOwnershipBudget = 3 * time.Second

// relayPublicationGuardTimeout bounds how long the per-frame publication guard
// waits for the target alias. A deletion or a long-running Resume holds that
// alias; a bounded wait lets transient ownership resolve so an acknowledged
// frame is still published, while the fan-out and its publicationDone drain can
// never be parked indefinitely.
const relayPublicationGuardTimeout = hubTransientOwnershipBudget

const (
	relayRetryMinDelay = 100 * time.Millisecond
	relayRetryMaxDelay = 5 * time.Second

	// relayGiveUpAfterFailures bounds how many consecutive re-dial failures
	// the recovery loop tolerates before it stops retrying in silence and
	// tells the reader their turn died (kata 3h02: a SIGKILLed daemon left an
	// open tab's spinner stalled forever with no diagnostic). A daemon that
	// answers localDaemonDialError never recovers on its own — recovery
	// needs the reader to act, via reload or a new turn — so nothing is
	// gained by waiting longer; three keeps a single transient blip from
	// firing a false alarm while still surfacing a genuinely dead session in
	// well under a second of backoff (100ms + 200ms + 400ms).
	relayGiveUpAfterFailures = 3
)

type relayRetryBackoff struct {
	delay time.Duration
}

func (b *relayRetryBackoff) Next() time.Duration {
	if b.delay == 0 {
		b.delay = relayRetryMinDelay
	} else {
		b.delay *= 2
		if b.delay > relayRetryMaxDelay {
			b.delay = relayRetryMaxDelay
		}
	}
	return b.delay
}

func (b *relayRetryBackoff) Reset() {
	b.delay = 0
}

func subscribeRelayRecovery(ctx context.Context, source appsource.Source, params appwire.ThreadReadParams) (<-chan appwire.Notification, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return source.SubscribeThread(ctx, params)
}

// relayGaveUpCapabilities is the action set the relay advertises beside the
// idle status it synthesizes when a mid-turn daemon stops answering. It is the
// hub's own answer, so it applies the same gate stampStatusCapabilities' closed
// branch uses: only a local thread is this hub's to answer for, because only a local
// session is the past index's to resume. A non-local (federated) source keeps
// the masked set it sent — nil means "no update", and advertising a resume
// story the hub cannot honour would offer actions it would refuse. The fork
// field is resolved through the same ownership fence a past read uses, so the
// pushed set and the read that follows it cannot drift.
func relayGaveUpCapabilities(cfg hubcore.WebConfig, relayKey string, thread appwire.Thread) *appwire.ThreadCapabilities {
	if !strings.HasPrefix(relayKey, "local:") {
		return nil
	}
	foreignOwner := thread.Evener.Harness != ""
	set := archivedCapabilities(foreignOwner)
	if foreignOwner {
		set.SharedNotes = archiveSharedNotes(thread.Evener.Capabilities.SharedNotes, false)
		return &set
	}
	set.ForkFromTurn = applyHubForkCapability(cfg, thread).Evener.Capabilities.ForkFromTurn
	set.VoiceArm = false
	return &set
}

// stampResyncTarget names the route a fanned-out daemon-gone resync is being
// delivered to. The relay publishes that frame with no target so it reaches
// every route the relay serves (a read-only child alias shares the root's
// relay session), and each subscriber acts on the ref it names, so each copy
// names the subscriber's own.
// relayGaveUpNotice is the error notice a relay publishes when it gives up
// on turnID's source: the cause of the last failed re-dial, anchored after
// entry (an entry position, ordinal + 1). The key is the hub's own, apart from
// the daemon's numbered notice keys.
func relayGaveUpNotice(turnID string, entry uint64, cause error) appwire.OverlayItem {
	const key = "notice:hub:relay-gave-up"
	// The announcement always has text, so SystemMessage always builds it.
	item, _ := apptranscript.SystemMessage(apptranscript.NoticeAnnouncement{
		EventKind:   appwire.ThreadItemEventKindError,
		Description: "Hub lost the connection to the session",
		Text:        "Hub lost the connection to the session: " + cause.Error(),
	}, key, turnID)
	return appwire.OverlayItem{
		Key:    key,
		Kind:   appwire.OverlayNotice,
		TurnID: turnID,
		Anchor: &appwire.ThreadItemPosition{Entry: entry, Item: appwire.NoticeAnchorItem},
		Item:   item,
	}
}

func stampResyncTarget(notification appwire.Notification, threadID, ref string) appwire.Notification {
	params, err := json.Marshal(appwire.ThreadResyncParams{ThreadID: threadID, Ref: ref})
	if err != nil {
		return notification
	}
	notification.Params = params
	return notification
}

// fillResyncThreadID fills the route's thread id into a resync that named only
// its ref. It preserves the daemon's epoch and boot generation, which a target
// stamp would drop, and leaves a resync that already names a thread or has no
// ref untouched.
func fillResyncThreadID(notification appwire.Notification, threadID string) appwire.Notification {
	if threadID == "" {
		return notification
	}
	var params appwire.ThreadResyncParams
	if err := json.Unmarshal(notification.Params, &params); err != nil || params.ThreadID != "" || params.Ref == "" {
		return notification
	}
	params.ThreadID = threadID
	encoded, err := json.Marshal(params)
	if err != nil {
		return notification
	}
	notification.Params = encoded
	return notification
}

// patchForkCapability writes the hub's forkFromTurn answer onto a capability
// update, clearing a stale daemon value when the fence refuses the action.
func patchForkCapability(status appwire.ThreadStatus, capabilities map[string]json.RawMessage, allowFork bool) {
	if allowFork && !hubForkRecoveryFenced(appwire.Thread{Status: status}) {
		capabilities["forkFromTurn"] = json.RawMessage("true")
		return
	}
	// Clear a stale daemon value as well as refusing to add the action. The
	// notification is the client's authoritative status transition.
	capabilities["forkFromTurn"] = json.RawMessage("false")
}

// patchPageBeforeCapability writes the hub's pageBefore answer onto a
// capability update.
func patchPageBeforeCapability(capabilities map[string]json.RawMessage, pageBefore bool) {
	capabilities["pageBefore"] = json.RawMessage(strconv.FormatBool(pageBefore))
}

// patchVoiceArmCapability writes the hub's voiceArm answer onto a capability
// update.
func patchVoiceArmCapability(capabilities map[string]json.RawMessage, voiceArm bool) {
	capabilities["voiceArm"] = json.RawMessage(strconv.FormatBool(voiceArm))
}

// relayCapabilityAnswers is the set of hub-owned capability answers a relayed
// status frame carries. Each one is resolved per route, because each depends on
// the thread that route names: forkFromTurn and voiceArm on the thread's
// identity and fences, pageBefore on whether this hub pages the ref.
type relayCapabilityAnswers struct {
	foreignOwner bool
	forkFromTurn bool
	pageBefore   bool
	voiceArm     bool
}

// stampStatusCapabilities stamps every hub-owned capability answer a relayed
// status frame carries — the closed-thread set, forkFromTurn, pageBefore and
// voiceArm — in one decode of the params and one encode of the result.
//
// The closed-thread set fills in the one status frame a daemon cannot describe:
// its own close (kata pk2d). Every other thread/status/changed already carries
// the action set that goes with the status it announces, stamped by the daemon
// at its own notification egress
// (server/appwire_status_stamps.go's stampCapabilitiesOnStatusChange). The close
// frame deliberately carries none, and rightly so: what a thread can still be
// asked to do once its daemon is gone is not the daemon's to say. It is this
// hub's — the next read is answered from the past index and a send there
// resumes the session (kata qp94), which is exactly what
// pastThreadCapabilities advertises. Left unstamped, a client keeps whatever
// the departing daemon last pushed; for a session that shut down MID-TURN that
// set says send=false, and an ended thread's composer is gated on precisely
// that bit, so the whole composer unmounts until a reload. A status and the
// capabilities beside it then agree however the thread ended, and what the
// close pushes is what the next read would return.
//
// This is one pass on purpose (#6421). Stamping each answer with its own decode
// and re-encode of the params cost six to eight JSON passes per route per status
// frame (measured: 14 for an open frame with a set, 16 for a close), against one
// params decode, one status decode, one capability-set decode and two encodes
// here. The fan-out is the one caller that wants every answer at once, which is
// why this lives beside the per-field patches rather than behind them.
//
// What a subscriber receives is unchanged. The output is the same map encoded
// the same way, so its keys stay sorted and every field the daemon sent beyond
// the ones this hub rewrites is passed through as it arrived.
func stampStatusCapabilities(notification appwire.Notification, answers relayCapabilityAnswers) appwire.Notification {
	if notification.Method != appwire.NotifyThreadStatusChanged {
		return notification
	}
	var params map[string]json.RawMessage
	if len(notification.Params) == 0 || json.Unmarshal(notification.Params, &params) != nil {
		return notification
	}
	// A status this hub cannot read makes the frame malformed: nothing below
	// rewrites anything. An absent status is not that — the patches still
	// answer, as they did.
	var status appwire.ThreadStatus
	statusRaw, hasStatus := params["status"]
	statusPresent := hasStatus && len(statusRaw) > 0
	if statusPresent && json.Unmarshal(statusRaw, &status) != nil {
		return notification
	}
	var capabilities map[string]json.RawMessage
	if statusPresent && status.Type == appwire.ThreadStatusClosed {
		// The one frame the daemon cannot describe: what a thread can still be
		// asked to do once its daemon is gone is this hub's answer.
		//
		// The close frame carries no capabilities, so the persisted opt-in
		// marker is not on the wire here. The hub's own ACP-owner signal is
		// the only per-thread candidate available, and a closed ACP thread
		// advertises no notes surface regardless: the saved-ACP capability
		// set carries no SharedNotes.
		set := archivedCapabilities(answers.foreignOwner)
		encoded, err := json.Marshal(set)
		if err != nil {
			return notification
		}
		if json.Unmarshal(encoded, &capabilities) != nil {
			return notification
		}
	} else {
		if raw := params["capabilities"]; len(raw) == 0 || json.Unmarshal(raw, &capabilities) != nil || capabilities == nil {
			return notification
		}
	}
	patchForkCapability(status, capabilities, answers.forkFromTurn)
	patchPageBeforeCapability(capabilities, answers.pageBefore)
	patchVoiceArmCapability(capabilities, answers.voiceArm)
	encoded, err := json.Marshal(capabilities)
	if err != nil {
		return notification
	}
	params["capabilities"] = encoded
	stamped, err := json.Marshal(params)
	if err != nil {
		return notification
	}
	notification.Params = stamped
	return notification
}

var observeHubRelay func(*hubRelay)

// observeHubRelayWait is read by the relay's background goroutines. Tests
// swap it while a fan-out may still be running, so the read and the restore
// must not be a plain variable's unsynchronized access.
var observeHubRelayWait atomic.Pointer[func()]

// fireObserveHubRelayWait reports a relay wait. Production never installs an
// observation, so this is a no-op there.
func fireObserveHubRelayWait() {
	if observe := observeHubRelayWait.Load(); observe != nil {
		(*observe)()
	}
}

// observeHubRelayDaemonGoneRetention runs after a daemon-gone delivery's
// target pass and before its retention is decided, so a test can release a
// joining read at that boundary. Production leaves it nil.
var observeHubRelayDaemonGoneRetention atomic.Pointer[func()]

// Test-only observations for the bounded pending-delivery queue, its delivery
// input, and authoritative route publication. Production never stores them;
// each call site is one load and nil check.
var observeHubRelayPending atomic.Pointer[func(int)]
var observeHubRelayPendingBackpressure atomic.Pointer[func()]
var observeHubRelayRoutePublication atomic.Pointer[func()]
var observeHubRelayDeliveryRead atomic.Pointer[func(string)]

// observeHubRelayAcceptEntry runs at the start of acceptDelivery, before the
// loop refreshes the wake it parks on, so a test can select an ordinary
// delivery while a departure is still retained. Production leaves it nil.
var observeHubRelayAcceptEntry atomic.Pointer[func()]

// observeHubRelayPendingKept runs when a pass over the pending deliveries
// keeps one whose route is still unresolved, before the pass looks at the next
// delivery, so a test can bind the route midway through the pass. Production
// leaves it nil.
var observeHubRelayPendingKept atomic.Pointer[func()]

// threadRelayTarget resolves the relay key (source.ID()+":"+threadID) and the
// bare threadID for a read-shaped request. This is the delivery routing
// identity, not the canonical session identity used to cancel pending reads.
// thread/read's relay, its recovery paths, and thread/unsubscribe use it.
func threadRelayTarget(source appsource.Source, params appwire.ThreadReadParams) (string, string, error) {
	threadID := strings.TrimSpace(params.ThreadID)
	refInput := strings.TrimSpace(params.Ref)
	if threadID == "" && refInput != "" {
		ref, err := appwire.ParseRef(refInput)
		if err != nil {
			return "", "", err
		}
		threadID = ref.ThreadID
	}
	if threadID == "" {
		return "", "", appwire.InvalidParams("threadId or ref is required")
	}
	return source.ID() + ":" + threadID, threadID, nil
}

// relayDeliveryTarget resolves the relay key a subscription is registered under,
// identically for thread/read's relay and the thread/unsubscribe that drops it.
//
// A federated source (anything but the local daemon) is addressed by its ref:
// the ref's suffix is the stable identity that survives an identity replacement,
// while a caller's bare threadId is the volatile current ID that moves across
// one. Keying such a read by the caller's threadId registered the relay under
// "host:<currentID>" while a ref-only thread/unsubscribe resolves
// "host:<stableRef>", so the downstream entry — and the source-side subscription
// behind it — was never dropped. The ref therefore wins whenever the request
// carries one, which is also what the local daemon path achieves through
// ResolveSubscriptionAdmission. The local daemon keeps threadRelayTarget's
// threadId preference: its admission already canonicalizes the identities, and
// its SecondaryKey deliberately names the delivery identity threadRelayTarget
// resolves.
func relayDeliveryTarget(source appsource.Source, params appwire.ThreadReadParams) (string, string, error) {
	if _, local := source.(*appsource.LocalDaemonSource); !local && strings.TrimSpace(params.Ref) != "" {
		ref, err := appwire.ParseRef(strings.TrimSpace(params.Ref))
		if err != nil {
			return "", "", err
		}
		if ref.ThreadID == "" {
			return "", "", appwire.InvalidParams("threadId or ref is required")
		}
		return source.ID() + ":" + ref.ThreadID, ref.ThreadID, nil
	}
	return threadRelayTarget(source, params)
}

type relayNotificationRouting int

const (
	relayNotificationUntargeted relayNotificationRouting = iota
	relayNotificationMalformed
	relayNotificationTargeted
)

// relayNotificationRoutingKey normalizes the authoritative identity carried
// by a relay frame. String ref has the same precedence as the browser reducer,
// including empty and syntactically invalid strings. Wrong-typed present
// fields are malformed rather than absent, so they cannot fall through.
func relayNotificationRoutingKey(notification appwire.Notification, sourceID string) (string, relayNotificationRouting) {
	var params map[string]json.RawMessage
	if len(notification.Params) == 0 || json.Unmarshal(notification.Params, &params) != nil {
		return "", relayNotificationMalformed
	}
	if raw, ok := params["ref"]; ok {
		var value any
		if json.Unmarshal(raw, &value) != nil {
			return "", relayNotificationMalformed
		}
		ref, ok := value.(string)
		if !ok {
			return "", relayNotificationMalformed
		}
		return ref, relayNotificationTargeted
	}
	if raw, ok := params["threadId"]; ok {
		var value any
		if json.Unmarshal(raw, &value) != nil {
			return "", relayNotificationMalformed
		}
		threadID, ok := value.(string)
		if !ok {
			return "", relayNotificationMalformed
		}
		return sourceID + ":" + threadID, relayNotificationTargeted
	}
	return "", relayNotificationUntargeted
}
