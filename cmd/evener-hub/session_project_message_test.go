package hub

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
	daemonserver "primeradiant.com/evener/server"
)

// projectRepository is the git origin every session of a project records.
const projectRepository = "github.com/example/evener"

// projectReceiver is one real session behind its daemon, with the messages
// its session holds and a count of the deliveries its daemon was asked to
// take. Like a session's journal, it keeps one message per delivery ID and
// answers a repeated ID from that acceptance.
type projectReceiver struct {
	daemon messageDaemon
	// arrived counts every delivery the daemon was asked to take, a
	// repeated ID included.
	arrived    int
	received   []agent.PeerMessage
	onAccepted func() // runs in the session once it has recorded a message
	// answer is what the session answers instead of a receipt, after it has
	// recorded the message.
	answer error
}

// startProjectReceiver starts a session that accepts every message it is
// sent.
func startProjectReceiver(t *testing.T) *projectReceiver {
	t.Helper()
	return startProjectReceiverIn(t, t.TempDir())
}

// startProjectReceiverIn is startProjectReceiver for a session that works in
// workDir.
func startProjectReceiverIn(t *testing.T, workDir string) *projectReceiver {
	t.Helper()
	r := &projectReceiver{}
	r.daemon = startMessageDaemonIn(t, &peersCallingAdapter{}, func(_ *agent.Session, m agent.PeerMessage) (appwire.SessionMessageDelivery, error) {
		r.arrived++
		if slices.ContainsFunc(r.received, func(kept agent.PeerMessage) bool { return kept.ID == m.ID }) {
			return appwire.SessionMessageWoken, nil
		}
		r.received = append(r.received, m)
		if r.onAccepted != nil {
			r.onAccepted()
		}
		return appwire.SessionMessageWoken, r.answer
	}, workDir)
	return r
}

func (r *projectReceiver) ref() string { return r.daemon.entry.WorkspaceRef }
func (r *projectReceiver) id() string  { return strings.TrimPrefix(r.ref(), "local:") }
func (r *projectReceiver) dir() string { return r.daemon.entry.WorkingDir }

// newProjectHub is a hub whose caller works in callerDir, whose tree records
// a repository for each directory in repositories and which runs receivers.
func newProjectHub(t *testing.T, callerDir string, repositories map[string]string, receivers ...*projectReceiver) *sessionOperations {
	t.Helper()
	caller := peerEntry(900, "caller")
	caller.WorkingDir = callerDir
	var daemons []messageDaemon
	for _, r := range receivers {
		daemons = append(daemons, r.daemon)
	}
	o := newMessageOperations(t, daemons, caller)
	o.navigation = projectsNavigation(t, repositories)
	return o
}

// sendProject sends text to the caller's project under messageID.
func sendProject(t *testing.T, o *sessionOperations, messageID, text string) (*appwire.SessionMessageResponse, error) {
	t.Helper()
	return (&messageHub{owner: o}).send(t, appwire.SessionMessageRequest{ClientMutationID: messageID, Text: text, ToProject: true})
}

// projectReceipt sends text to the caller's project under messageID and
// returns the receipt of the accepted send.
func projectReceipt(t *testing.T, o *sessionOperations, messageID, text string) *appwire.SessionProjectReceipt {
	t.Helper()
	receipt, err := sendProject(t, o, messageID, text)
	if err != nil {
		t.Fatalf("project send: %v", err)
	}
	if receipt == nil || receipt.Project == nil {
		t.Fatalf("receipt = %+v, want a project receipt", receipt)
	}
	return receipt.Project
}

// sortedReceiptRefs lists the receivers one receipt bucket names, in order.
func sortedReceiptRefs[T any](bucket []T, ref func(T) string) []string {
	var refs []string
	for _, item := range bucket {
		refs = append(refs, ref(item))
	}
	slices.Sort(refs)
	return refs
}

// addExitedSession gives the hub an exited session that worked in dir, and
// reports every session the hub resumes from then on.
func addExitedSession(t *testing.T, o *sessionOperations, dir string) func() string {
	t.Helper()
	root := t.TempDir()
	buildRPCParentSessionWithWorkingDir(t, filepath.Join(root, "projects", "project-past-0000000000"), dir)
	o.cfg.Past = newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	o.cfg.RunDir = t.TempDir()
	resumed := ""
	o.cfg.Spawner = &fakeRPCSpawner{resume: func(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
		resumed = req.SessionID
		return rendezvous.Entry{}, nil
	}}
	o.resolve = NewWebServer(o.cfg).resolveTopLevelSessionRef
	return func() string { return resumed }
}

// archiveReceiversProject files the receivers' past entries under a project the
// archive marks archived, so each of their running sessions is archived by its
// project's decision while its daemon keeps running.
func archiveReceiversProject(t *testing.T, o *sessionOperations, projectID string, receivers ...*projectReceiver) {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", projectID)
	for _, r := range receivers {
		buildRPCSessionWithWorkingDir(t, stateDir, r.id(), r.dir())
	}
	o.cfg.Past = newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	archive := hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db"))
	if err := archive.Set("", "project", projectID, true, time.Now()); err != nil {
		t.Fatal(err)
	}
	o.cfg.Archive = archive
}

// clearDaemon replaces the session instance behind a daemon's ref the way a
// Clear does: the ref stays and the instance behind it changes, so a delivery
// that names the listed instance is refused as stale and one that names the
// replacement reaches that replacement.
func clearDaemon(t *testing.T, d messageDaemon) {
	t.Helper()
	replacement := "cleared-" + d.entry.SessionID
	identity, err := daemonserver.PrepareAppIdentityForRef("local", replacement, d.entry.WorkspaceRef, "")
	if err != nil {
		t.Fatal(err)
	}
	d.daemon.ReplaceAppIdentity(identity.WithBootGeneration("2@cleared"), nil)
	d.daemon.UpdateSessionInfo(replacement, "", "")
}

// scriptedHubClient stands in for the hub at the far end of a bridge.
type scriptedHubClient struct {
	invoke func(context.Context, appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error)
}

func (*scriptedHubClient) State(context.Context) (appwire.ManagerView, error) {
	return appwire.ManagerView{}, appwire.MethodNotFound(appwire.MethodRuntimeSessionState)
}

func (*scriptedHubClient) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	return nil, appwire.MethodNotFound(appwire.MethodRuntimeSessionWatch)
}

func (c *scriptedHubClient) Invoke(ctx context.Context, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	return c.invoke(ctx, request)
}

// attachPeer registers a hub that identified itself on a bridge to o.
func attachPeer(t *testing.T, o *sessionOperations, hubID string, client appwire.SessionHubClient) {
	t.Helper()
	if err := o.controllers.add(t.Context(), hubID, client); err != nil {
		t.Fatal(err)
	}
}

// emptyRoster is a far hub's answer that holds no project and no running
// session.
func emptyRoster(context.Context, appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	return appwire.SessionOperationResponse{Actor: appwire.SessionActor{Kind: "peer"}, Projects: &appwire.ProjectRosterResponse{
		Projects: []appwire.ProjectRosterProject{}, Sessions: []appwire.SessionPeer{},
	}}, nil
}

// lostAnswerHubClient stands in for a bridge to a real hub and loses the
// first answer to a message, the way a dropped connection does. The far hub
// knows the asking hub as source.
type lostAnswerHubClient struct {
	hub    *sessionOperations
	source string
	lost   atomic.Bool
}

func (c *lostAnswerHubClient) State(ctx context.Context) (appwire.ManagerView, error) {
	return (&scriptedHubClient{}).State(ctx)
}

func (c *lostAnswerHubClient) Watch(ctx context.Context, request appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	return (&scriptedHubClient{}).Watch(ctx, request)
}

func (c *lostAnswerHubClient) Invoke(ctx context.Context, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	response, err := c.hub.answerHub(withHostRoutingOrigin(ctx, hostRoutingOriginBridge), c.source, request)
	if request.Message != nil && !c.lost.Swap(true) {
		return appwire.SessionOperationResponse{}, appwire.Unavailable("the bridge dropped the answer")
	}
	return response, err
}

// A project message reaches the running sessions of every clone of the
// caller's repository on this hub once, charges the sender once and leaves
// the caller out; an exited session of the repository is not resumed.
func TestProjectMessageReachesRunningSessionsOfEveryClone(t *testing.T) {
	t.Parallel()
	first, second := startProjectReceiver(t), startProjectReceiver(t)
	callerDir, exitedDir := t.TempDir(), t.TempDir()
	o := newProjectHub(t, callerDir, map[string]string{
		callerDir: projectRepository, first.dir(): projectRepository, second.dir(): projectRepository, exitedDir: projectRepository,
	}, first, second)
	resumed := addExitedSession(t, o, exitedDir)
	const text = "Heads up: I am rewriting the queue."

	receipt := projectReceipt(t, o, "m1", text)

	want := []string{first.ref(), second.ref()}
	slices.Sort(want)
	if got := sortedReceiptRefs(receipt.Delivered, func(d appwire.SessionProjectDelivered) string { return d.Ref }); !slices.Equal(got, want) {
		t.Fatalf("delivered %v, want the two running clones %v and no caller", got, want)
	}
	for _, d := range receipt.Delivered {
		if d.Delivery != string(appwire.SessionMessageWoken) {
			t.Errorf("%s was delivered as %q", d.Ref, d.Delivery)
		}
	}
	if len(receipt.NotDelivered)+len(receipt.Unknown)+len(receipt.Unreachable) != 0 {
		t.Fatalf("receipt = %+v, want every receiver delivered", receipt)
	}
	if receipt.Counts != (appwire.SessionProjectCounts{Delivered: 2}) {
		t.Errorf("counts = %+v", receipt.Counts)
	}
	if receipt.Scope != (appwire.SessionCallerScope{Repository: projectRepository}) || receipt.MessageID != "m1" {
		t.Errorf("scope = %+v, message = %q", receipt.Scope, receipt.MessageID)
	}
	for _, r := range []*projectReceiver{first, second} {
		if len(r.received) != 1 {
			t.Fatalf("%s received %d messages, want one", r.ref(), len(r.received))
		}
		m := r.received[0]
		wantID, err := identifier.DeriveDeliveryID("m1", r.ref(), o.hubID)
		if err != nil {
			t.Fatal(err)
		}
		if m.ID != wantID || m.FromRef != "local:caller" || m.FromName != "caller" || m.Text != text {
			t.Errorf("%s received %+v", r.ref(), m)
		}
		if provenance.SessionMessages(m.Provenance) != 1 {
			t.Errorf("%s lineage holds %d messages, want this send", r.ref(), provenance.SessionMessages(m.Provenance))
		}
	}
	if resumed() != "" {
		t.Errorf("resumed %q, want an exited session left alone", resumed())
	}
	if n := len(o.messageRates.sent["local:caller"]); n != 1 {
		t.Errorf("the send was charged %d times, want once", n)
	}
}

// A receiver cleared between the listing and its delivery is reported as not
// delivered, and the session that replaced it receives nothing.
func TestProjectMessagePinsTheListedInstance(t *testing.T) {
	t.Parallel()
	// Whichever session is delivered first clears the other, as a user's
	// Clear would between the listing and that delivery.
	one, other := startProjectReceiver(t), startProjectReceiver(t)
	var clearOnce sync.Once
	one.onAccepted = func() { clearOnce.Do(func() { clearDaemon(t, other.daemon) }) }
	other.onAccepted = func() { clearOnce.Do(func() { clearDaemon(t, one.daemon) }) }
	callerDir := t.TempDir()
	o := newProjectHub(t, callerDir, map[string]string{callerDir: projectRepository, one.dir(): projectRepository, other.dir(): projectRepository}, one, other)
	receivers := map[string]*projectReceiver{one.ref(): one, other.ref(): other}

	receipt := projectReceipt(t, o, "m1", "Are you touching the parser?")

	if len(receipt.Delivered) != 1 || len(receipt.NotDelivered) != 1 || len(receipt.Unknown) != 0 {
		t.Fatalf("receipt = %+v, want one delivery and one refusal", receipt)
	}
	delivered, refused := receipt.Delivered[0].Ref, receipt.NotDelivered[0].Ref
	if delivered == refused || receivers[delivered] == nil || receivers[refused] == nil {
		t.Fatalf("delivered %q and refused %q, want the two different receivers", delivered, refused)
	}
	if len(receivers[delivered].received) != 1 || len(receivers[refused].received) != 0 {
		t.Errorf("delivered %s holds %d messages and cleared %s holds %d, want one and none", delivered, len(receivers[delivered].received), refused, len(receivers[refused].received))
	}
	if receipt.NotDelivered[0].Reason == "" {
		t.Error("the cleared receiver's refusal carries no reason")
	}
}

// A project archived while a receiver's daemon still runs: that receiver is
// reported not delivered and its session receives nothing.
func TestProjectMessageSkipsArchivedReceiverWithRunningDaemon(t *testing.T) {
	t.Parallel()
	kept, archived := startProjectReceiver(t), startProjectReceiver(t)
	callerDir := t.TempDir()
	o := newProjectHub(t, callerDir, map[string]string{callerDir: projectRepository, kept.dir(): projectRepository, archived.dir(): projectRepository}, kept, archived)
	archiveReceiversProject(t, o, "project-archived-0000000000", archived)

	receipt := projectReceipt(t, o, "m1", "Anyone else on this?")

	if got := sortedReceiptRefs(receipt.Delivered, func(d appwire.SessionProjectDelivered) string { return d.Ref }); !slices.Equal(got, []string{kept.ref()}) {
		t.Errorf("delivered %v, want %s alone", got, kept.ref())
	}
	if got := sortedReceiptRefs(receipt.NotDelivered, func(n appwire.SessionProjectNotDelivered) string { return n.Ref }); !slices.Equal(got, []string{archived.ref()}) {
		t.Errorf("not delivered %v, want the archived %s", got, archived.ref())
	} else if receipt.NotDelivered[0].Reason == "" {
		t.Error("the archived receiver's refusal carries no reason")
	}
	if len(receipt.Unknown) != 0 || receipt.Counts != (appwire.SessionProjectCounts{Delivered: 1, NotDelivered: 1}) {
		t.Errorf("receipt = %+v, want one delivery, one refusal and nothing unknown", receipt)
	}
	if len(archived.received) != 0 || len(kept.received) != 1 {
		t.Errorf("archived %s received %d and kept %s received %d, want none and one", archived.ref(), len(archived.received), kept.ref(), len(kept.received))
	}
}

// Over a real two-hub bridge, a project send from the controller reaches the
// host's running session as a project delivery of the listed instance: the
// host records it under the derived delivery ID, charges nothing, and never
// resumes an exited session.
func TestProjectMessageReachesHostReceiverThroughExistingSend(t *testing.T) {
	t.Parallel()
	onHost := startProjectReceiver(t)
	exitedDir := t.TempDir()
	host := newProjectHub(t, t.TempDir(), map[string]string{onHost.dir(): projectRepository, exitedDir: projectRepository}, onHost)
	resumed := addExitedSession(t, host, exitedDir)
	callerDir := t.TempDir()
	controller := newProjectHub(t, callerDir, map[string]string{callerDir: projectRepository})
	const hostID = "alpha-id"
	connectHubReporting(t, controller, "controller-id", host, "alpha", hostID)

	receipt := projectReceipt(t, controller, "m1", "The build is red on main.")

	remoteRef := "alpha:" + onHost.id()
	if got := sortedReceiptRefs(receipt.Delivered, func(d appwire.SessionProjectDelivered) string { return d.Ref }); !slices.Equal(got, []string{remoteRef}) {
		t.Fatalf("delivered %v, want the host session %s", got, remoteRef)
	}
	if len(receipt.Unreachable)+len(receipt.NotDelivered)+len(receipt.Unknown) != 0 {
		t.Errorf("receipt = %+v, want nothing unreachable or refused", receipt)
	}
	if receipt.Scope != (appwire.SessionCallerScope{Repository: projectRepository}) {
		t.Errorf("scope = %+v", receipt.Scope)
	}
	if len(onHost.received) != 1 {
		t.Fatalf("the host session received %d messages, want one", len(onHost.received))
	}
	m := onHost.received[0]
	deliveryID, err := identifier.DeriveDeliveryID("m1", onHost.ref(), hostID)
	if err != nil {
		t.Fatal(err)
	}
	if m.ID != deliveryID || m.FromRef != "controller-id:caller" || m.FromProject != filepath.Base(callerDir) {
		t.Errorf("the host session received %+v, want the delivery %s from the controller's caller in project %s", m, deliveryID, filepath.Base(callerDir))
	}
	record, ok := host.messageRates.lookup(deliveryID)
	if !ok || record.Instance != onHost.id() || record.Sender != "controller-id:caller" || record.Outcome.Kind != deliveryAccepted {
		t.Errorf("the host's record = %+v, %v, want the accepted delivery to the listed instance", record, ok)
	}
	if len(host.messageRates.sent) != 0 {
		t.Errorf("the host charged %d senders for a project delivery, want none", len(host.messageRates.sent))
	}
	if n := len(controller.messageRates.sent["local:caller"]); n != 1 {
		t.Errorf("the controller charged the caller %d times, want the send alone", n)
	}
	if resumed() != "" {
		t.Errorf("the host resumed %q, want an exited receiver left alone", resumed())
	}
}

// A hub that accepts a delivery and loses its answer is sent the same
// delivery ID once more: it answers from its record and the session holds
// one message.
func TestProjectMessageResendAfterLostAnswerDeliversOnce(t *testing.T) {
	t.Parallel()
	onReceiverHub := startProjectReceiver(t)
	receiverHub := newProjectHub(t, t.TempDir(), map[string]string{onReceiverHub.dir(): projectRepository}, onReceiverHub)
	callerDir := t.TempDir()
	senderHub := newProjectHub(t, callerDir, map[string]string{callerDir: projectRepository})
	const receiverID = "receiver-id"
	bridge := &lostAnswerHubClient{hub: receiverHub, source: senderHub.hubID}
	attachPeer(t, senderHub, receiverID, bridge)

	receipt := projectReceipt(t, senderHub, "m1", "The build is red on main.")

	remoteRef := receiverID + ":" + onReceiverHub.id()
	if got := sortedReceiptRefs(receipt.Delivered, func(d appwire.SessionProjectDelivered) string { return d.Ref }); !slices.Equal(got, []string{remoteRef}) {
		t.Fatalf("delivered %v, want the far session %s after the resend", got, remoteRef)
	}
	if len(receipt.Unknown)+len(receipt.NotDelivered)+len(receipt.Unreachable) != 0 {
		t.Errorf("receipt = %+v, want nothing unknown or refused once the resend was answered", receipt)
	}
	if len(onReceiverHub.received) != 1 {
		t.Fatalf("the far session holds %d messages, want one", len(onReceiverHub.received))
	}
	deliveryID, err := identifier.DeriveDeliveryID("m1", onReceiverHub.ref(), receiverID)
	if err != nil {
		t.Fatal(err)
	}
	if onReceiverHub.received[0].ID != deliveryID {
		t.Errorf("the far session holds a message under %q, want the derived delivery %s", onReceiverHub.received[0].ID, deliveryID)
	}
	if !bridge.lost.Load() {
		t.Error("no answer was lost, so the resend was not exercised")
	}
}

// A host that cannot be reached is named as unreachable with exact counts
// and the send continues; a peer that refuses the roster read is named with
// that reason; a caller alone is accepted while a host is unanswered and
// refused once every source in scope has answered without a receiver.
func TestProjectMessageReportsUnreachableHostAndScope(t *testing.T) {
	t.Parallel()
	callerDir := t.TempDir()

	t.Run("host that cannot be reached", func(t *testing.T) {
		t.Parallel()
		local := startProjectReceiver(t)
		o := newProjectHub(t, callerDir, map[string]string{callerDir: projectRepository, local.dir(): projectRepository}, local)
		addRemoteHost(o, "alpha", nil)
		// A far hub of an Evener that predates the roster member rejects the
		// unknown field of a well-formed request.
		const olderEvener = `json: unknown field "projects"`
		attachPeer(t, o, "older-id", &scriptedHubClient{invoke: func(context.Context, appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
			return appwire.SessionOperationResponse{}, appwire.InvalidParams(olderEvener)
		}})
		// A hub of an Evener that predates the roster operation itself answers
		// that it has no such method.
		attachPeer(t, o, "no-roster-id", &scriptedHubClient{invoke: func(context.Context, appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
			return appwire.SessionOperationResponse{}, appwire.MethodNotFound(appwire.MethodHubSessionToolsPeer)
		}})

		receipt := projectReceipt(t, o, "m1", "The build is red on main.")

		if got := sortedReceiptRefs(receipt.Delivered, func(d appwire.SessionProjectDelivered) string { return d.Ref }); !slices.Equal(got, []string{local.ref()}) {
			t.Errorf("delivered %v, want the local session %s", got, local.ref())
		}
		unreachable := map[string]string{}
		for _, host := range receipt.Unreachable {
			unreachable[host.Host] = host.Reason
		}
		if len(unreachable) != 3 || unreachable["alpha"] == "" || unreachable["older-id"] == "" || strings.Contains(unreachable["older-id"], olderEvener) {
			t.Errorf("unreachable = %+v, want alpha, older-id and no-roster-id each with a reason of its own, not the peer's decoding text", receipt.Unreachable)
		}
		if unreachable["no-roster-id"] == "" || unreachable["no-roster-id"] != unreachable["older-id"] {
			t.Errorf("the reason for a hub without the roster operation = %q, want the reason for a hub that rejects the roster request (%q)", unreachable["no-roster-id"], unreachable["older-id"])
		}
		if receipt.Counts != (appwire.SessionProjectCounts{Delivered: 1, Unreachable: 3}) {
			t.Errorf("counts = %+v, want the sizes of the lists", receipt.Counts)
		}
		if receipt.Scope != (appwire.SessionCallerScope{Repository: projectRepository}) {
			t.Errorf("scope = %+v, want the repository", receipt.Scope)
		}
	})

	t.Run("caller alone", func(t *testing.T) {
		t.Parallel()
		unanswered := newProjectHub(t, callerDir, map[string]string{callerDir: projectRepository})
		addRemoteHost(unanswered, "alpha", nil)
		receipt := projectReceipt(t, unanswered, "m1", "The build is red on main.")
		if len(receipt.Delivered)+len(receipt.NotDelivered)+len(receipt.Unknown) != 0 {
			t.Errorf("receipt = %+v, want no receiver", receipt)
		}
		if len(receipt.Unreachable) != 1 || receipt.Unreachable[0].Host != "alpha" {
			t.Errorf("unreachable = %+v, want alpha alone", receipt.Unreachable)
		}

		answered := newProjectHub(t, callerDir, map[string]string{callerDir: projectRepository})
		attachPeer(t, answered, "peer-id", &scriptedHubClient{invoke: emptyRoster})
		for name, o := range map[string]*sessionOperations{"a peer that answered": answered, "no peer at all": newProjectHub(t, callerDir, map[string]string{callerDir: projectRepository})} {
			_, err := sendProject(t, o, "m1", "The build is red on main.")
			if outcome := messageOutcome(err); err == nil || outcome != appwire.MutationOutcomeNotAccepted {
				t.Errorf("%s: err = %v (outcome %q), want the send refused as empty", name, err, outcome)
			}
		}
	})
}

// A caller in a directory that recorded no repository sends to the sessions
// beside it alone: no peer hub is asked, nothing is reported unreachable, and
// with no other session there the send is refused as empty.
func TestProjectMessageFromDirectoryWithoutRepositoryEndsAtLocalRoster(t *testing.T) {
	t.Parallel()
	var asked atomic.Int32
	spy := &scriptedHubClient{invoke: func(ctx context.Context, r appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
		asked.Add(1)
		return emptyRoster(ctx, r)
	}}

	callerDir := t.TempDir()
	alone := newProjectHub(t, callerDir, map[string]string{callerDir: ""})
	addRemoteHost(alone, "alpha", nil)
	attachPeer(t, alone, "peer-id", spy)
	if _, err := sendProject(t, alone, "m1", "Anyone?"); messageOutcome(err) != appwire.MutationOutcomeNotAccepted {
		t.Fatalf("a caller alone: err = %v, want the send refused as having no other session", err)
	}

	neighbor := startProjectReceiver(t)
	onHost := startProjectReceiver(t)
	host := newProjectHub(t, t.TempDir(), map[string]string{onHost.dir(): projectRepository}, onHost)
	beside := newProjectHub(t, neighbor.dir(), map[string]string{neighbor.dir(): ""}, neighbor)
	attachPeer(t, beside, "peer-id", spy)
	connectHubReporting(t, beside, "controller-id", host, "alpha", "alpha-id")

	receipt := projectReceipt(t, beside, "m2", "Anyone?")

	if got := sortedReceiptRefs(receipt.Delivered, func(d appwire.SessionProjectDelivered) string { return d.Ref }); !slices.Equal(got, []string{neighbor.ref()}) {
		t.Errorf("delivered %v, want the session beside the caller %s", got, neighbor.ref())
	}
	if len(receipt.Unreachable)+len(receipt.NotDelivered)+len(receipt.Unknown) != 0 {
		t.Errorf("receipt = %+v, want nothing unreachable, refused or unknown", receipt)
	}
	if receipt.Scope != (appwire.SessionCallerScope{Directory: resolvedProject(t, neighbor.dir()).ID, Host: appwire.LocalSourceID}) {
		t.Errorf("scope = %+v, want the caller's directory", receipt.Scope)
	}
	if len(neighbor.received) != 1 || len(onHost.received) != 0 {
		t.Errorf("the neighbor received %d and the host session %d, want one and none", len(neighbor.received), len(onHost.received))
	}
	if asked.Load() != 0 {
		t.Errorf("the peer hub was asked %d times, want a directory scope to end at the local roster", asked.Load())
	}
}

// A session whose working directory was deleted keeps the project navigation
// filed it under, as the rail does: a send from it reaches the other running
// sessions of that project instead of being refused for a missing directory.
// The hub's own capture supplies that project, from the entry its index saved
// while the directory still existed.
func TestProjectMessageFromDeletedDirectoryReachesRecordedProject(t *testing.T) {
	t.Parallel()
	// One checkout: the receiver works at its root and the caller worked in a
	// directory of it that has since been removed.
	root := t.TempDir()
	gittest.Run(t, root, "init", "-q")
	neighbor := startProjectReceiverIn(t, root)
	gone := filepath.Join(root, "gone")
	if err := os.Mkdir(gone, 0o755); err != nil {
		t.Fatal(err)
	}
	project := resolvedProject(t, root)
	caller := peerEntry(900, "02wMz5Txv1C3Hut0M8GCeB")
	caller.WorkingDir = gone
	o := newMessageOperations(t, []messageDaemon{neighbor.daemon}, caller)
	// The index filed the caller under the project in the state directory the
	// project's ID names, as it does for every saved session.
	stateRoot := t.TempDir()
	buildRPCSessionWithWorkingDir(t, filepath.Join(stateRoot, "projects", project.ID), caller.SessionID, gone)
	o.cfg.Past = newRebuiltPastIndex(t, filepath.Join(stateRoot, "projects", "*"))
	web := NewWebServer(o.cfg)
	o.navigation = newNavigationService(navigationServiceConfig{Source: webNavigationSource{web: web}})
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}

	hub := &messageHub{owner: o, caller: "local:" + caller.SessionID}
	response, err := hub.send(t, appwire.SessionMessageRequest{ClientMutationID: "m1", Text: "Anyone still here?", ToProject: true})
	if err != nil {
		t.Fatalf("project send: %v", err)
	}
	if response == nil || response.Project == nil {
		t.Fatalf("receipt = %+v, want a project receipt", response)
	}
	receipt := response.Project

	if got := sortedReceiptRefs(receipt.Delivered, func(d appwire.SessionProjectDelivered) string { return d.Ref }); !slices.Equal(got, []string{neighbor.ref()}) {
		t.Errorf("delivered %v, want the session beside the caller %s", got, neighbor.ref())
	}
	if receipt.Scope != (appwire.SessionCallerScope{Directory: project.ID, Host: appwire.LocalSourceID}) {
		t.Errorf("scope = %+v, want the caller's recorded project", receipt.Scope)
	}
	if len(neighbor.received) != 1 {
		t.Errorf("the neighbor received %d messages, want one", len(neighbor.received))
	}
}

// Two configured names that reach one hub list that hub's receiver once and
// deliver once.
func TestProjectMessageTwoNamesForOneHubDeliverOnce(t *testing.T) {
	t.Parallel()
	onHost := startProjectReceiver(t)
	host := newProjectHub(t, t.TempDir(), map[string]string{onHost.dir(): projectRepository}, onHost)
	callerDir := t.TempDir()
	controller := newProjectHub(t, callerDir, map[string]string{callerDir: projectRepository})
	upstream := hostPeerServer(t, host, "alpha-id")
	dialController(t, controller, "controller-id", "alpha", "", upstream)
	dialController(t, controller, "controller-id", "beta", "", upstream)

	receipt := projectReceipt(t, controller, "m1", "The build is red on main.")

	refs := sortedReceiptRefs(receipt.Delivered, func(d appwire.SessionProjectDelivered) string { return d.Ref })
	if len(refs) != 1 || !strings.HasSuffix(refs[0], ":"+onHost.id()) {
		t.Fatalf("delivered %v, want the host session %s once", refs, onHost.id())
	}
	if len(receipt.Unreachable)+len(receipt.NotDelivered)+len(receipt.Unknown) != 0 || receipt.Counts != (appwire.SessionProjectCounts{Delivered: 1}) {
		t.Errorf("receipt = %+v, want one delivery and nothing else", receipt)
	}
	if len(onHost.received) != 1 {
		t.Errorf("the host session received %d messages, want one", len(onHost.received))
	}
}

// A send refused outright, because no other session of its project runs,
// leaves the sender's rate window: a session alone can keep trying and is
// never rate limited, while an accepted send counts once, also when a host
// could not be reached.
func TestProjectMessageRefusedSendLeavesTheSendersWindow(t *testing.T) {
	t.Parallel()
	callerDir := t.TempDir()
	alone := newProjectHub(t, callerDir, map[string]string{callerDir: projectRepository})
	const attempts = maxSessionMessagesPerWindow + 5
	for i := range attempts {
		_, err := sendProject(t, alone, fmt.Sprintf("m%d", i), "Anyone?")
		if outcome := messageOutcome(err); err == nil || outcome != appwire.MutationOutcomeNotAccepted {
			t.Fatalf("send %d: err = %v (outcome %q), want the empty send refused", i, err, outcome)
		}
	}
	if n := len(alone.messageRates.sent["local:caller"]); n != 0 {
		t.Errorf("after %d refused sends the caller's window holds %d messages, want none", attempts, n)
	}

	unanswered := newProjectHub(t, callerDir, map[string]string{callerDir: projectRepository})
	addRemoteHost(unanswered, "alpha", nil)
	projectReceipt(t, unanswered, "m1", "Anyone?")
	if n := len(unanswered.messageRates.sent["local:caller"]); n != 1 {
		t.Errorf("an accepted send left %d messages in the caller's window, want one", n)
	}
}

// A receiver whose deletion starts before its delivery is not reported as
// delivered: the delivery is fenced and the session receives nothing.
func TestProjectDeliveryHoldsDeletionFence(t *testing.T) {
	t.Parallel()
	receiver := startProjectReceiver(t)
	callerDir := t.TempDir()
	o := newProjectHub(t, callerDir, map[string]string{callerDir: projectRepository, receiver.dir(): projectRepository}, receiver)
	o.cfg.ResumeLocks = hubcore.NewResumeLocks()
	o.cfg.DeletionStore = deletedTargetStore(t, t.TempDir(), resolvedProject(t, receiver.dir()).ID, receiver.ref(), receiver.id())

	receipt := projectReceipt(t, o, "m1", "The build is red on main.")

	if len(receipt.Delivered) != 0 || len(receipt.Unknown) != 0 || len(receipt.NotDelivered) != 1 || receipt.NotDelivered[0].Ref != receiver.ref() {
		t.Fatalf("receipt = %+v, want the deleting receiver refused and neither delivered nor unknown", receipt)
	}
	if len(receiver.received) != 0 {
		t.Errorf("the deleting session received %d messages, want none", len(receiver.received))
	}
}

// withdrawReceiver takes a receiver's session out of the hub's roster, as a
// daemon that exited is, or one that has not started yet.
func withdrawReceiver(t *testing.T, o *sessionOperations, gone *projectReceiver) {
	t.Helper()
	var kept []hubcore.LiveEntry
	for _, entry := range o.cfg.Roster.Listing() {
		if peerRef(entry) != gone.ref() {
			kept = append(kept, entry)
		}
	}
	o.cfg.Roster = hubcore.NewRosterWithEntries(kept...)
}

// listReceiver puts a receiver's running session into the hub's roster, as a
// session that started since the hub came up is listed once it runs.
func listReceiver(t *testing.T, o *sessionOperations, started *projectReceiver) {
	t.Helper()
	entry := hubcore.LiveEntry{Entry: started.daemon.entry, SessionID: started.daemon.entry.SessionID, Status: appwire.ThreadStatusIdle}
	o.cfg.Roster = hubcore.NewRosterWithEntries(append(o.cfg.Roster.Listing(), entry)...)
}

// outageHubClient stands in for a bridge to a real hub that loses every
// message while down: the far hub still answers its roster, so a send lists
// its sessions, but no delivery reaches it until the outage ends. offline
// loses the roster read too, as a host that cannot be reached at all.
type outageHubClient struct {
	hub     *sessionOperations
	source  string
	down    atomic.Bool
	offline atomic.Bool
	// dropAnswers is how many message answers still to lose after the host
	// hub gave them, so its record holds a delivery the sender never saw.
	dropAnswers atomic.Int32
}

func (c *outageHubClient) State(ctx context.Context) (appwire.ManagerView, error) {
	return (&scriptedHubClient{}).State(ctx)
}

func (c *outageHubClient) Watch(ctx context.Context, request appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	return (&scriptedHubClient{}).Watch(ctx, request)
}

func (c *outageHubClient) Invoke(ctx context.Context, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	if c.down.Load() && (request.Message != nil || c.offline.Load()) {
		return appwire.SessionOperationResponse{}, appwire.Unavailable("the bridge dropped the request")
	}
	response, err := c.hub.answerHub(withHostRoutingOrigin(ctx, hostRoutingOriginBridge), c.source, request)
	if err == nil && request.Message != nil && c.dropAnswers.Load() > 0 {
		c.dropAnswers.Add(-1)
		return appwire.SessionOperationResponse{}, appwire.Unavailable("the bridge lost the answer")
	}
	return response, err
}

// After the first attempt's answer is lost, the same message ID is answered
// from the hub's record of that send: a receiver that exited since is still
// reported delivered, a receiver whose delivery ended unknown is attempted
// once more and reported from that attempt, and no session that accepted the
// message sees it twice.
func TestProjectMessageRetryAnswersFromRecords(t *testing.T) {
	t.Parallel()
	exited, unsettled := startProjectReceiver(t), startProjectReceiver(t)
	// The session records the message and loses the receipt it should answer.
	unsettled.answer = appwire.InternalError("receipt lost")
	callerDir := t.TempDir()
	o := newProjectHub(t, callerDir, map[string]string{
		callerDir: projectRepository, exited.dir(): projectRepository, unsettled.dir(): projectRepository,
	}, exited, unsettled)

	first := projectReceipt(t, o, "m1", "The build is red on main.")

	if got := sortedReceiptRefs(first.Delivered, func(d appwire.SessionProjectDelivered) string { return d.Ref }); !slices.Equal(got, []string{exited.ref()}) {
		t.Fatalf("first attempt delivered %v, want %s alone", got, exited.ref())
	}
	if !slices.Equal(first.Unknown, []string{unsettled.ref()}) {
		t.Fatalf("first attempt left %v unknown, want %s", first.Unknown, unsettled.ref())
	}
	if first.KnownRecord {
		t.Error("a first attempt reported a known record")
	}
	withdrawReceiver(t, o, exited)

	again := projectReceipt(t, o, "m1", "")

	if !again.KnownRecord {
		t.Error("the retry reported no known record")
	}
	want := []string{exited.ref(), unsettled.ref()}
	if got := sortedReceiptRefs(again.Delivered, func(d appwire.SessionProjectDelivered) string { return d.Ref }); !slices.Equal(got, want) {
		t.Errorf("the retry delivered %v, want %v", got, want)
	}
	if len(again.NotDelivered)+len(again.Unknown)+len(again.Unreachable) != 0 || again.Counts != (appwire.SessionProjectCounts{Delivered: 2}) {
		t.Errorf("the retry's receipt = %+v, want two deliveries and nothing else", again)
	}
	for _, r := range []*projectReceiver{exited, unsettled} {
		if len(r.received) != 1 {
			t.Errorf("%s holds %d messages, want one", r.ref(), len(r.received))
		}
	}
	if exited.arrived != 1 || unsettled.arrived != 2 {
		t.Errorf("the exited receiver's daemon took %d deliveries and the unsettled one's %d, want the first attempt's alone and one more", exited.arrived, unsettled.arrived)
	}
	if n := len(o.messageRates.sent["local:caller"]); n != 1 {
		t.Errorf("the caller's window holds %d messages after the retry, want the first attempt's charge alone", n)
	}
}

// A hub restart forgets every record, so a retry that carries the original
// text is a first attempt of its ID: it lists the sessions running then,
// repeats nothing to a receiver that accepted the first attempt, reaches a
// session that started since and reports that it found no record. Each
// daemon keeps its own record of a delivery, which is what stops the repeat.
func TestProjectMessageRetryAfterRestartIsFirstAttempt(t *testing.T) {
	t.Parallel()
	accepted, startedSince := startProjectReceiver(t), startProjectReceiver(t)
	callerDir := t.TempDir()
	o := newProjectHub(t, callerDir, map[string]string{
		callerDir: projectRepository, accepted.dir(): projectRepository, startedSince.dir(): projectRepository,
	}, accepted, startedSince)
	withdrawReceiver(t, o, startedSince)
	const text = "The build is red on main."
	if first := projectReceipt(t, o, "m1", text); len(first.Delivered) != 1 {
		t.Fatalf("the first attempt delivered %+v, want the one running session", first.Delivered)
	}
	// The hub restarts, and the second session starts.
	o.messageRates = sessionMessageRates{}
	listReceiver(t, o, startedSince)

	again := projectReceipt(t, o, "m1", text)

	if again.KnownRecord {
		t.Error("the retry after a restart reported a known record")
	}
	want := []string{accepted.ref(), startedSince.ref()}
	if got := sortedReceiptRefs(again.Delivered, func(d appwire.SessionProjectDelivered) string { return d.Ref }); !slices.Equal(got, want) {
		t.Errorf("the retry delivered %v, want %v", got, want)
	}
	if len(again.NotDelivered)+len(again.Unknown)+len(again.Unreachable) != 0 {
		t.Errorf("the retry's receipt = %+v, want nothing refused, unknown or unreachable", again)
	}
	for _, r := range []*projectReceiver{accepted, startedSince} {
		if len(r.received) != 1 || r.received[0].Text != text {
			t.Errorf("%s holds %+v, want the text once", r.ref(), r.received)
		}
	}
	if accepted.arrived != 2 {
		t.Errorf("the accepted session's daemon took %d deliveries, want the first attempt's and the retry's", accepted.arrived)
	}
	if id, err := identifier.DeriveDeliveryID("m1", accepted.ref(), o.hubID); err != nil || accepted.received[0].ID != id {
		t.Errorf("the accepted session holds the message under %q, want the first attempt's delivery %s", accepted.received[0].ID, id)
	}
}

// A retry by an ID the hub has no record of, carrying no text, is refused
// before any receiver is listed: nothing is sent, no host is asked, and the
// sender's window does not pay for it.
func TestProjectMessageRetryWithoutRecordOrTextIsRefused(t *testing.T) {
	t.Parallel()
	receiver := startProjectReceiver(t)
	callerDir := t.TempDir()
	o := newProjectHub(t, callerDir, map[string]string{callerDir: projectRepository, receiver.dir(): projectRepository}, receiver)
	var asked atomic.Int32
	attachPeer(t, o, "peer-id", &scriptedHubClient{invoke: func(ctx context.Context, r appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
		asked.Add(1)
		return emptyRoster(ctx, r)
	}})

	_, err := sendProject(t, o, "never-sent", "")

	if outcome := messageOutcome(err); err == nil || outcome != appwire.MutationOutcomeNotAccepted {
		t.Fatalf("a retry with no record and no text: err = %v (outcome %q), want it refused", err, outcome)
	}
	if asked.Load() != 0 {
		t.Errorf("the peer hub was asked %d times, want no receiver listed", asked.Load())
	}
	if len(receiver.received) != 0 {
		t.Errorf("the receiver holds %+v, want nothing sent", receiver.received)
	}
	if n := len(o.messageRates.sent["local:caller"]); n != 0 {
		t.Errorf("the caller's window holds %d messages, want none", n)
	}
}

// A retry that carries no text replays the envelope the hub recorded for its
// message ID, and a retry with different text is refused without reaching a
// receiver.
func TestProjectMessageRetryReplaysRecordedText(t *testing.T) {
	t.Parallel()
	onHost := startProjectReceiver(t)
	host := newProjectHub(t, t.TempDir(), map[string]string{onHost.dir(): projectRepository}, onHost)
	callerDir := t.TempDir()
	o := newProjectHub(t, callerDir, map[string]string{callerDir: projectRepository})
	bridge := &outageHubClient{hub: host, source: o.hubID}
	bridge.down.Store(true)
	attachPeer(t, o, "host-id", bridge)
	remoteRef := "host-id:" + onHost.id()
	const text = "The build is red on main."

	first := projectReceipt(t, o, "m1", text)

	if !slices.Equal(first.Unknown, []string{remoteRef}) {
		t.Fatalf("the first attempt left %v unknown, want %s alone while the bridge is down", first.Unknown, remoteRef)
	}
	bridge.down.Store(false)

	replayed := projectReceipt(t, o, "m1", "")

	if !replayed.KnownRecord {
		t.Error("the retry reported no known record")
	}
	if got := sortedReceiptRefs(replayed.Delivered, func(d appwire.SessionProjectDelivered) string { return d.Ref }); !slices.Equal(got, []string{remoteRef}) {
		t.Fatalf("the retry delivered %v, want %s from the attempted delivery", got, remoteRef)
	}
	if len(onHost.received) != 1 || onHost.received[0].Text != text || onHost.arrived != 1 {
		t.Fatalf("the host session holds %+v after %d deliveries, want the recorded text once", onHost.received, onHost.arrived)
	}

	if _, err := sendProject(t, o, "m1", "A different text"); messageOutcome(err) != appwire.MutationOutcomeNotAccepted {
		t.Fatalf("a retry with different text: err = %v (outcome %q), want it refused", err, messageOutcome(err))
	}
	if len(onHost.received) != 1 {
		t.Errorf("the host session holds %d messages after the refused retry, want one", len(onHost.received))
	}
	if again := projectReceipt(t, o, "m1", ""); again.Counts != (appwire.SessionProjectCounts{Delivered: 1}) {
		t.Errorf("after the refused retry a replay answered %+v, want the recorded delivery alone", again)
	}
}

// A host that was unreachable when the send was made and answers by the
// retry is asked again: its sessions receive the message once, the retry's
// receipt names none unreachable, and a receiver the first send delivered to
// receives nothing again.
func TestProjectMessageRetryReasksAnUnreachableHost(t *testing.T) {
	t.Parallel()
	local := startProjectReceiver(t)
	callerDir := t.TempDir()
	o := newProjectHub(t, callerDir, map[string]string{callerDir: projectRepository, local.dir(): projectRepository}, local)
	onHost := startProjectReceiver(t)
	host := newProjectHub(t, t.TempDir(), map[string]string{onHost.dir(): projectRepository}, onHost)
	bridge := &outageHubClient{hub: host, source: o.hubID}
	bridge.down.Store(true)
	bridge.offline.Store(true)
	attachPeer(t, o, "host-id", bridge)
	const text = "The build is red on main."

	first := projectReceipt(t, o, "m1", text)

	if len(first.Unreachable) != 1 || first.Unreachable[0].Host != "host-id" {
		t.Fatalf("the first attempt reported %+v unreachable, want the host alone", first.Unreachable)
	}
	if onHost.arrived != 0 {
		t.Fatalf("the host's daemon took %d deliveries while its hub was unreachable, want none", onHost.arrived)
	}
	bridge.down.Store(false)
	bridge.offline.Store(false)

	again := projectReceipt(t, o, "m1", "")

	if !again.KnownRecord {
		t.Error("the retry reported no known record")
	}
	want := []string{local.ref(), "host-id:" + onHost.id()}
	slices.Sort(want)
	if got := sortedReceiptRefs(again.Delivered, func(d appwire.SessionProjectDelivered) string { return d.Ref }); !slices.Equal(got, want) {
		t.Errorf("the retry delivered %v, want %v", got, want)
	}
	if len(again.Unreachable) != 0 || len(again.NotDelivered) != 0 || len(again.Unknown) != 0 {
		t.Errorf("the retry's receipt = %+v, want nothing unreachable, refused or unknown", again)
	}
	if len(onHost.received) != 1 || onHost.arrived != 1 {
		t.Errorf("the host session holds %d messages after %d deliveries, want the message once", len(onHost.received), onHost.arrived)
	}
	if local.arrived != 1 || len(local.received) != 1 {
		t.Errorf("the local session took %d deliveries and holds %d messages, want the first attempt's alone", local.arrived, len(local.received))
	}
}

// A host recorded unreachable that is no longer listed by the retry is asked
// by nothing, so its sessions have yet to receive: the retry's receipt and
// the stored record keep naming it unreachable.
func TestProjectMessageRetryKeepsAnAbsentHostUnreachable(t *testing.T) {
	t.Parallel()
	local := startProjectReceiver(t)
	callerDir := t.TempDir()
	o := newProjectHub(t, callerDir, map[string]string{callerDir: projectRepository, local.dir(): projectRepository}, local)
	addRemoteHost(o, "alpha", nil)

	first := projectReceipt(t, o, "m1", "The build is red on main.")

	if len(first.Unreachable) != 1 || first.Unreachable[0].Host != "alpha" || first.Unreachable[0].Reason == "" {
		t.Fatalf("the first attempt reported %+v unreachable, want alpha with a reason", first.Unreachable)
	}
	o.sources.Remove("alpha")
	if hubs := o.peerHubs(); len(hubs) != 0 {
		t.Fatalf("the hub still lists %v, want no host to ask", hubs)
	}

	again := projectReceipt(t, o, "m1", "")

	if !again.KnownRecord {
		t.Error("the retry reported no known record")
	}
	if len(again.Unreachable) != 1 || again.Unreachable[0].Host != "alpha" || again.Unreachable[0].Reason == "" {
		t.Errorf("the retry reported %+v unreachable, want the absent host with its reason", again.Unreachable)
	}
	if again.Counts != (appwire.SessionProjectCounts{Delivered: 1, Unreachable: 1}) {
		t.Errorf("the retry's counts = %+v, want the first attempt's delivery kept and the host still unreachable", again.Counts)
	}
	if record, ok := o.messageRates.projectSend("local:caller", "m1"); !ok || len(record.Unreachable) != 1 || record.Unreachable[0].Host != "alpha" {
		t.Errorf("the stored record = %+v, %v, want it still naming the host unreachable", record, ok)
	}
	if local.arrived != 1 || len(local.received) != 1 {
		t.Errorf("the local session took %d deliveries and holds %d messages, want the first attempt's alone", local.arrived, len(local.received))
	}
}

// A receiver whose delivery ended unknown stays unknown when the retry's new
// attempt is refused before it reaches the receiver: the first attempt may
// have delivered, and only a confirmed acceptance settles it.
func TestProjectMessageRetryKeepsAnUnknownDeliveryWhenRefused(t *testing.T) {
	t.Parallel()
	local := startProjectReceiver(t)
	callerDir := t.TempDir()
	o := newProjectHub(t, callerDir, map[string]string{callerDir: projectRepository, local.dir(): projectRepository}, local)
	// The bridge to the host loses every delivery while its roster still
	// answers, so both attempts of the host's delivery end unknown.
	onHost := startProjectReceiver(t)
	host := newProjectHub(t, t.TempDir(), map[string]string{onHost.dir(): projectRepository}, onHost)
	bridge := &outageHubClient{hub: host, source: o.hubID}
	bridge.down.Store(true)
	lifetime, endBridge := context.WithCancel(t.Context())
	if err := o.controllers.add(lifetime, o.hubID, bridge); err != nil {
		t.Fatal(err)
	}
	onHostRef := o.hubID + ":" + onHost.id()

	first := projectReceipt(t, o, "m1", "The build is red on main.")

	if !slices.Equal(first.Unknown, []string{onHostRef}) || len(first.NotDelivered) != 0 {
		t.Fatalf("the first attempt reported unknown %v and not delivered %v, want %s unknown alone", first.Unknown, first.NotDelivered, onHostRef)
	}
	// The bridge is gone by the retry, so no hub is asked for the receiver and
	// the new attempt is refused before anything is sent.
	endBridge()
	testwait.Until(t, "the hub to stop listing the ended bridge", func() bool { return len(o.peerHubs()) == 0 })

	again := projectReceipt(t, o, "m1", "")

	if !again.KnownRecord {
		t.Error("the retry reported no known record")
	}
	if !slices.Equal(again.Unknown, []string{onHostRef}) || len(again.NotDelivered) != 0 {
		t.Errorf("the retry reported unknown %v and not delivered %+v, want %s still unknown and nothing refused", again.Unknown, again.NotDelivered, onHostRef)
	}
	if again.Counts != (appwire.SessionProjectCounts{Delivered: 1, Unknown: 1}) {
		t.Errorf("the retry's counts = %+v, want the first attempt's delivery and one unknown receiver", again.Counts)
	}
	record, ok := o.messageRates.projectSend("local:caller", "m1")
	if !ok || len(record.Unknown) != 1 || record.Unknown[0].ref != onHostRef || len(record.NotDelivered) != 0 {
		t.Errorf("the stored record = %+v, %v, want %s still unknown and nothing refused", record, ok, onHostRef)
	}
}

// A project delivery whose answer is lost is sent once more at once; when that
// resend is refused, the refusal describes the resend and the delivery stays
// unknown.
func TestProjectMessageLostAnswerStaysUnknownWhenItsResendIsRefused(t *testing.T) {
	t.Parallel()
	local := startProjectReceiver(t)
	callerDir := t.TempDir()
	o := newProjectHub(t, callerDir, map[string]string{callerDir: projectRepository, local.dir(): projectRepository}, local)
	receiver := identifier.MustNewSessionID()
	roster := appwire.ProjectRosterResponse{Sessions: []appwire.SessionPeer{
		{Ref: "peer-id:" + receiver, InstanceID: receiver + "-instance", Repository: projectRepository},
	}}
	var deliveries atomic.Int32
	attachPeer(t, o, "peer-id", &scriptedHubClient{invoke: func(_ context.Context, r appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
		switch {
		case r.Projects != nil:
			return appwire.SessionOperationResponse{Projects: &roster}, nil
		case r.Message != nil:
			if deliveries.Add(1) == 1 {
				return appwire.SessionOperationResponse{}, appwire.Unavailable("the answer was lost")
			}
			return appwire.SessionOperationResponse{}, appwire.InvalidRequest("that session is not running").NotAccepted(r.Message.ClientMutationID)
		default:
			return appwire.SessionOperationResponse{}, appwire.InvalidRequest("unexpected request")
		}
	}})

	receipt := projectReceipt(t, o, "m1", "The build is red on main.")

	if got := deliveries.Load(); got != 2 {
		t.Errorf("the host was sent %d deliveries, want the attempt and its resend", got)
	}
	if !slices.Equal(receipt.Unknown, []string{"peer-id:" + receiver}) || len(receipt.NotDelivered) != 0 {
		t.Errorf("the receipt reported unknown %v and not delivered %+v, want the receiver unknown alone", receipt.Unknown, receipt.NotDelivered)
	}
}

// A host whose hub predates project deliveries answers the roster but rejects
// the delivery itself: the receiver is reported not delivered with a reason of
// its own, nothing is sent again for it, and the host is not named unreachable.
func TestProjectMessageReportsAPeerThatCannotTakeTheDelivery(t *testing.T) {
	t.Parallel()
	local := startProjectReceiver(t)
	callerDir := t.TempDir()
	o := newProjectHub(t, callerDir, map[string]string{callerDir: projectRepository, local.dir(): projectRepository}, local)
	receiver := identifier.MustNewSessionID()
	const peerText = `json: unknown field "projectDelivery"`
	roster := appwire.ProjectRosterResponse{Sessions: []appwire.SessionPeer{
		{Ref: "peer-id:" + receiver, InstanceID: receiver + "-instance", Repository: projectRepository},
	}}
	var deliveries atomic.Int32
	attachPeer(t, o, "peer-id", &scriptedHubClient{invoke: func(_ context.Context, r appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
		switch {
		case r.Projects != nil:
			return appwire.SessionOperationResponse{Projects: &roster}, nil
		case r.Message != nil:
			deliveries.Add(1)
			return appwire.SessionOperationResponse{}, appwire.InvalidParams(peerText)
		default:
			return appwire.SessionOperationResponse{}, appwire.InvalidRequest("unexpected request")
		}
	}})
	const text = "The build is red on main."

	first := projectReceipt(t, o, "m1", text)

	if len(first.NotDelivered) != 1 || first.NotDelivered[0].Ref != "peer-id:"+receiver || first.NotDelivered[0].Reason == "" || strings.Contains(first.NotDelivered[0].Reason, peerText) {
		t.Errorf("the first attempt reported not delivered %+v, want the receiver with a reason of the hub's own, not the peer's decoding text", first.NotDelivered)
	}
	if len(first.Unknown) != 0 || len(first.Unreachable) != 0 {
		t.Errorf("the first attempt reported unknown %v and unreachable %+v, want neither", first.Unknown, first.Unreachable)
	}
	if got := deliveries.Load(); got != 1 {
		t.Errorf("the host was sent %d deliveries, want the one it rejected", got)
	}

	again := projectReceipt(t, o, "m1", "")

	if len(again.NotDelivered) != 1 || again.NotDelivered[0].Ref != "peer-id:"+receiver || len(again.Unknown) != 0 {
		t.Errorf("the retry reported not delivered %+v and unknown %v, want the receiver still not delivered and nothing unknown", again.NotDelivered, again.Unknown)
	}
	if got := deliveries.Load(); got != 1 {
		t.Errorf("the host was sent %d deliveries in all, want nothing retried for the receiver", got)
	}
}

// A project retry sends the recorded message as it was first sent, whichever
// turn asks for it: a delivery repeated after a lost answer carries the first
// attempt's provenance whether or not the retry supplied the text.
func TestProjectMessageRetryCarriesTheRecordedProvenance(t *testing.T) {
	t.Parallel()
	local := startProjectReceiver(t)
	callerDir := t.TempDir()
	o := newProjectHub(t, callerDir, map[string]string{callerDir: projectRepository, local.dir(): projectRepository}, local)
	receiver := identifier.MustNewSessionID()
	roster := appwire.ProjectRosterResponse{Sessions: []appwire.SessionPeer{
		{Ref: "peer-id:" + receiver, InstanceID: receiver + "-instance", Repository: projectRepository},
	}}
	var mu sync.Mutex
	var carried []*provenance.Causal
	attachPeer(t, o, "peer-id", &scriptedHubClient{invoke: func(_ context.Context, r appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
		switch {
		case r.Projects != nil:
			return appwire.SessionOperationResponse{Projects: &roster}, nil
		case r.Message != nil:
			mu.Lock()
			carried = append(carried, provenance.Clone(r.Message.Provenance))
			mu.Unlock()
			// Every answer is lost, so every retry delivers to the receiver again.
			return appwire.SessionOperationResponse{}, appwire.Unavailable("the answer was lost")
		default:
			return appwire.SessionOperationResponse{}, appwire.InvalidRequest("unexpected request")
		}
	}})
	hub := &messageHub{owner: o}
	const text = "The build is red on main."
	recorded := provenance.WithSessionMessage(nil, "local:caller", "first-turn")
	later := provenance.WithSessionMessage(nil, "local:caller", "later-turn")
	for _, attempt := range []appwire.SessionMessageRequest{
		{ClientMutationID: "m1", Text: text, ToProject: true, Provenance: recorded},
		{ClientMutationID: "m1", Text: text, ToProject: true, Provenance: later},
		{ClientMutationID: "m1", ToProject: true, Provenance: later},
	} {
		if _, err := hub.send(t, attempt); err != nil {
			t.Fatalf("send: %v", err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(carried) == 0 {
		t.Fatal("the host was sent no delivery")
	}
	for n, got := range carried {
		if !reflect.DeepEqual(got, recorded) {
			t.Errorf("delivery %d carried provenance %+v, want the recorded lineage %+v", n, got, recorded)
		}
	}
}

// A receiver whose delivery never answers holds the send only for the bound
// every delivery gets: the send returns, the receiver is reported unknown
// under its delivery ID, and the receivers after it on that hub are still
// attempted.
func TestProjectMessageBoundsAStalledReceiver(t *testing.T) {
	t.Parallel()
	callerDir := t.TempDir()
	o := newProjectHub(t, callerDir, map[string]string{callerDir: projectRepository})
	stalled, later := identifier.MustNewSessionID(), identifier.MustNewSessionID()
	roster := appwire.ProjectRosterResponse{Sessions: []appwire.SessionPeer{
		{Ref: "peer-id:" + stalled, InstanceID: stalled + "-instance", Repository: projectRepository},
		{Ref: "peer-id:" + later, InstanceID: later + "-instance", Repository: projectRepository},
	}}
	attachPeer(t, o, "peer-id", &scriptedHubClient{invoke: func(ctx context.Context, r appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
		switch {
		case r.Projects != nil:
			return appwire.SessionOperationResponse{Projects: &roster}, nil
		case r.Message == nil:
			return appwire.SessionOperationResponse{}, appwire.InvalidRequest("unexpected request")
		case r.Message.Ref == "local:"+stalled:
			// The session commits the message and never answers while its
			// connection stays open.
			<-ctx.Done()
			return appwire.SessionOperationResponse{}, ctx.Err()
		default:
			return appwire.SessionOperationResponse{Message: &appwire.SessionMessageResponse{Delivery: appwire.SessionMessageWoken, MessageID: r.Message.ClientMutationID}}, nil
		}
	}})

	var returned atomic.Bool
	var receipt *appwire.SessionMessageResponse
	var err error
	go func() {
		defer returned.Store(true)
		receipt, err = (&messageHub{owner: o}).sendInContext(t.Context(), appwire.SessionMessageRequest{ClientMutationID: "m1", Text: "The build is red on main.", ToProject: true})
	}()
	testwait.Until(t, "the send to return past its stalled receiver", returned.Load)
	if err != nil || receipt == nil || receipt.Project == nil {
		t.Fatalf("the send = %+v, %v, want a receipt", receipt, err)
	}
	if !slices.Equal(receipt.Project.Unknown, []string{"peer-id:" + stalled}) {
		t.Errorf("unknown = %v, want the stalled receiver alone", receipt.Project.Unknown)
	}
	if got := sortedReceiptRefs(receipt.Project.Delivered, func(d appwire.SessionProjectDelivered) string { return d.Ref }); !slices.Equal(got, []string{"peer-id:" + later}) {
		t.Errorf("delivered = %v, want the receiver after the stalled one", got)
	}
}

// Two routes are one hub only when both prove the same instance: two names for
// one hub deliver to each of its sessions once, while two hubs that report one
// ID with different verified keys are each asked and each deliver once.
func TestProjectMessageAsksEachProvenHubOnce(t *testing.T) {
	t.Parallel()
	const sharedID = "shared-id"
	newController := func(t *testing.T) *sessionOperations {
		t.Helper()
		callerDir := t.TempDir()
		return newProjectHub(t, callerDir, map[string]string{callerDir: projectRepository})
	}
	receiverRef := func(name string, r *projectReceiver) string { return name + ":" + r.id() }

	t.Run("two names for one hub", func(t *testing.T) {
		t.Parallel()
		o := newController(t)
		onHost := startProjectReceiver(t)
		host := newProjectHub(t, t.TempDir(), map[string]string{onHost.dir(): projectRepository}, onHost)
		upstream := hostPeerServer(t, host, sharedID)
		first := dialController(t, o, o.hubID, "alpha", "", upstream)
		second := dialController(t, o, o.hubID, "beta", "", upstream)
		if first.PeerHubKey() == "" || first.PeerHubKey() != second.PeerHubKey() {
			t.Fatalf("the two names proved keys %q and %q, want one verified key", first.PeerHubKey(), second.PeerHubKey())
		}

		receipt := projectReceipt(t, o, "m1", "The build is red on main.")

		if got := sortedReceiptRefs(receipt.Delivered, func(d appwire.SessionProjectDelivered) string { return d.Ref }); len(got) != 1 {
			t.Errorf("delivered %v, want the host's one session once", got)
		}
		if onHost.arrived != 1 {
			t.Errorf("the host's session took %d deliveries, want one", onHost.arrived)
		}
	})

	t.Run("one ID, two hubs", func(t *testing.T) {
		t.Parallel()
		o := newController(t)
		first, second := startProjectReceiver(t), startProjectReceiver(t)
		hostA := newProjectHub(t, t.TempDir(), map[string]string{first.dir(): projectRepository}, first)
		hostB := newProjectHub(t, t.TempDir(), map[string]string{second.dir(): projectRepository}, second)
		upstreamA, upstreamB := hostPeerServer(t, hostA, sharedID), hostPeerServer(t, hostB, sharedID)
		alpha := dialController(t, o, o.hubID, "alpha", "", upstreamA)
		beta := dialController(t, o, o.hubID, "beta", "", upstreamB)
		if alpha.PeerHubKey() == "" || beta.PeerHubKey() == "" || alpha.PeerHubKey() == beta.PeerHubKey() {
			t.Fatalf("the two hubs proved keys %q and %q, want two different verified keys", alpha.PeerHubKey(), beta.PeerHubKey())
		}

		receipt := projectReceipt(t, o, "m1", "The build is red on main.")

		want := []string{receiverRef("alpha", first), receiverRef("beta", second)}
		slices.Sort(want)
		if got := sortedReceiptRefs(receipt.Delivered, func(d appwire.SessionProjectDelivered) string { return d.Ref }); !slices.Equal(got, want) {
			t.Errorf("delivered %v, want each hub's session once: %v", got, want)
		}
		if first.arrived != 1 || second.arrived != 1 {
			t.Errorf("the hubs' sessions took %d and %d deliveries, want one each", first.arrived, second.arrived)
		}
	})
}

// A receiver the first send ran out of time before trying is reported not
// delivered, and a retry by ID reaches it: it receives the message once, the
// receiver whose delivery was unsettled is attempted once more, and every
// session ends holding one copy.
func TestProjectMessageRetryReachesUntriedReceivers(t *testing.T) {
	t.Parallel()
	receivers := []*projectReceiver{startProjectReceiver(t), startProjectReceiver(t), startProjectReceiver(t)}
	// The first delivery the send reaches holds its session's acceptance until
	// the send has run out of time, so no other receiver is tried.
	gate := make(chan struct{})
	entered := make(chan struct{}, len(receivers))
	for _, r := range receivers {
		r.onAccepted = func() { entered <- struct{}{}; <-gate }
	}
	callerDir := t.TempDir()
	directories := map[string]string{callerDir: projectRepository}
	for _, r := range receivers {
		directories[r.dir()] = projectRepository
	}
	o := newProjectHub(t, callerDir, directories, receivers...)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	held := &messageHub{owner: o}
	type outcome struct {
		receipt *appwire.SessionProjectReceipt
		err     error
	}
	done := make(chan outcome, 1)
	go func() {
		response, err := held.sendInContext(ctx, appwire.SessionMessageRequest{ClientMutationID: "m1", Text: "The build is red on main.", ToProject: true})
		if err == nil && response != nil {
			done <- outcome{receipt: response.Project}
			return
		}
		done <- outcome{err: err}
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("no delivery reached its session")
	}
	cancel()
	close(gate)
	var first outcome
	select {
	case first = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the send did not return once it ran out of time")
	}
	if first.err != nil || first.receipt == nil {
		t.Fatalf("the first attempt ended with %v, want a receipt", first.err)
	}
	if len(first.receipt.NotDelivered) != 2 {
		t.Fatalf("the first attempt reported %+v not delivered, want the two receivers it never reached", first.receipt.NotDelivered)
	}
	var untried []*projectReceiver
	for _, r := range receivers {
		if len(r.received) == 0 {
			untried = append(untried, r)
		}
	}
	if len(untried) != 2 {
		t.Fatalf("%d sessions hold no message, want the two untried ones", len(untried))
	}

	again := projectReceipt(t, o, "m1", "")

	if got := sortedReceiptRefs(again.Delivered, func(d appwire.SessionProjectDelivered) string { return d.Ref }); len(got) != len(receivers) {
		t.Errorf("the retry delivered %v, want every receiver", got)
	}
	if len(again.NotDelivered)+len(again.Unknown)+len(again.Unreachable) != 0 {
		t.Errorf("the retry's receipt = %+v, want nothing refused, unknown or unreachable", again)
	}
	for _, r := range receivers {
		if len(r.received) != 1 {
			t.Errorf("%s holds %d messages after the retry, want one", r.ref(), len(r.received))
		}
	}
	for _, r := range untried {
		if r.arrived != 1 {
			t.Errorf("%s's daemon took %d deliveries, want the retry's alone", r.ref(), r.arrived)
		}
	}
}

// A hub restart forgets every record, so a retry that carries the original
// text is a first attempt: with the only receiver gone since, it is refused
// as empty, nothing is sent and the sender's window keeps nothing.
func TestProjectMessageRetryAfterRestartWithNoReceiverIsRefusedAsEmpty(t *testing.T) {
	t.Parallel()
	receiver := startProjectReceiver(t)
	callerDir := t.TempDir()
	o := newProjectHub(t, callerDir, map[string]string{callerDir: projectRepository, receiver.dir(): projectRepository}, receiver)
	const text = "The build is red on main."
	if first := projectReceipt(t, o, "m1", text); len(first.Delivered) != 1 {
		t.Fatalf("the first attempt delivered %+v, want the one running session", first.Delivered)
	}
	// The hub restarts, and the session exits.
	o.messageRates = sessionMessageRates{}
	withdrawReceiver(t, o, receiver)

	_, err := sendProject(t, o, "m1", text)

	if outcome := messageOutcome(err); err == nil || outcome != appwire.MutationOutcomeNotAccepted {
		t.Fatalf("the retry after a restart: err = %v (outcome %q), want it refused as empty", err, outcome)
	}
	if receiver.arrived != 1 || len(receiver.received) != 1 {
		t.Errorf("the exited session's daemon took %d deliveries and it holds %d messages, want the first attempt's alone", receiver.arrived, len(receiver.received))
	}
	if n := len(o.messageRates.sent["local:caller"]); n != 0 {
		t.Errorf("the refused retry left %d messages in the sender's window, want none", n)
	}
}

// A receiver a host lists without a session instance cannot be delivered to:
// it is reported not delivered with a reason, and nothing is sent to its host
// for it.
func TestProjectMessageRefusesReceiverListedWithoutInstance(t *testing.T) {
	t.Parallel()
	callerDir := t.TempDir()
	o := newProjectHub(t, callerDir, map[string]string{callerDir: projectRepository})
	listed, unlisted := identifier.MustNewSessionID(), identifier.MustNewSessionID()
	roster := appwire.ProjectRosterResponse{Sessions: []appwire.SessionPeer{
		{Ref: "peer-id:" + listed, InstanceID: listed + "-instance", Repository: projectRepository},
		{Ref: "peer-id:" + unlisted, Repository: projectRepository},
	}}
	var sent atomic.Int32
	attachPeer(t, o, "peer-id", &scriptedHubClient{invoke: func(_ context.Context, r appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
		switch {
		case r.Projects != nil:
			return appwire.SessionOperationResponse{Projects: &roster}, nil
		case r.Message != nil:
			sent.Add(1)
			return appwire.SessionOperationResponse{Message: &appwire.SessionMessageResponse{Delivery: appwire.SessionMessageWoken, MessageID: r.Message.ClientMutationID}}, nil
		}
		return appwire.SessionOperationResponse{}, appwire.InvalidRequest("unexpected request")
	}})

	receipt := projectReceipt(t, o, "m1", "The build is red on main.")

	if got := sortedReceiptRefs(receipt.Delivered, func(d appwire.SessionProjectDelivered) string { return d.Ref }); !slices.Equal(got, []string{"peer-id:" + listed}) {
		t.Errorf("delivered %v, want the listed receiver alone", got)
	}
	if got := sortedReceiptRefs(receipt.NotDelivered, func(n appwire.SessionProjectNotDelivered) string { return n.Ref }); !slices.Equal(got, []string{"peer-id:" + unlisted}) {
		t.Errorf("not delivered %v, want the receiver named without an instance", got)
	} else if receipt.NotDelivered[0].Reason == "" {
		t.Error("the receiver's refusal carries no reason")
	}
	if sent.Load() != 1 {
		t.Errorf("the host was sent %d deliveries, want the listed receiver's alone", sent.Load())
	}
}

// messageHub is a hub whose roster holds a sender and one receiver with a real
// daemon and session behind it.
type messageHub struct {
	owner    *sessionOperations
	receiver string
	// caller is the session the hub sends as; an empty value is the test
	// caller.
	caller    string
	delivered []agent.PeerMessage
	answer    error // what the receiving session returns instead of a receipt
}

func newMessageHub(t *testing.T, others ...hubcore.LiveEntry) *messageHub {
	t.Helper()
	h := &messageHub{}
	receiver := startMessageDaemon(t, &peersCallingAdapter{}, func(_ *agent.Session, m agent.PeerMessage) (appwire.SessionMessageDelivery, error) {
		h.delivered = append(h.delivered, m)
		return appwire.SessionMessageWoken, h.answer
	})
	h.receiver = receiver.entry.WorkspaceRef
	h.owner = newMessageOperations(t, []messageDaemon{receiver}, append([]hubcore.LiveEntry{peerEntry(1, "caller")}, others...)...)
	return h
}

// messageDaemon is one real session behind its daemon, which a test can
// re-identify the way a Clear does.
type messageDaemon struct {
	session *agent.Session
	entry   rendezvous.Entry
	daemon  *daemonserver.Server
}

func startMessageDaemon(t *testing.T, adapter llm.ProviderAdapter, accept func(*agent.Session, agent.PeerMessage) (appwire.SessionMessageDelivery, error)) messageDaemon {
	t.Helper()
	return startMessageDaemonIn(t, adapter, accept, t.TempDir())
}

// startMessageDaemonIn is startMessageDaemon for a session that works in
// workDir.
func startMessageDaemonIn(t *testing.T, adapter llm.ProviderAdapter, accept func(*agent.Session, agent.PeerMessage) (appwire.SessionMessageDelivery, error), workDir string) messageDaemon {
	t.Helper()
	client := llm.NewClient()
	client.Register(adapter)
	stateDir := t.TempDir()
	session, err := agent.NewSession(client, provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), agent.SessionConfig{StateDir: stateDir, Sandbox: "off", MaxSubagentDepth: 2, PeerMessaging: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Close)
	ref := "local:" + session.ID()
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "test-token"})
	t.Cleanup(daemon.Close)
	identity, err := daemonserver.PrepareAppIdentityForRef("local", session.ID(), ref, session.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	daemon.ReplaceAppIdentity(identity.WithBootGeneration("1@messages"), nil)
	daemon.UpdateSessionInfo(session.ID(), "", "")
	daemon.SetState("idle")
	daemon.SetSessionTools(func() *agent.Session { return session })
	daemon.WireTranscriptHistory(session)
	daemon.SetSessionMessageFunc(func(m agent.PeerMessage) (appwire.SessionMessageDelivery, error) {
		return accept(session, m)
	})
	upstream := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	t.Cleanup(upstream.Close)
	return messageDaemon{session: session, entry: rendezvous.Entry{PID: 1, Protocol: appwire.ProtocolVersion, Endpoint: upstream.URL, SourceID: "local", ThreadID: session.ID(), SessionID: session.ID(), WorkspaceRef: ref, InstanceID: session.ID(), HubToken: "test-token", WorkingDir: workDir, StateDir: stateDir}, daemon: daemon}
}

// newMessageOperations is a hub bound to daemons, whose roster also lists
// others.
func newMessageOperations(t *testing.T, daemons []messageDaemon, others ...hubcore.LiveEntry) *sessionOperations {
	t.Helper()
	var entries []appsource.LocalDaemonEntry
	var roster []hubcore.LiveEntry
	for i, d := range daemons {
		d.entry.PID = 1000 + i // the roster keys its sessions by process
		entries = append(entries, appsource.LocalDaemonEntry{Entry: d.entry, SessionID: d.entry.SessionID})
		roster = append(roster, hubcore.LiveEntry{Entry: d.entry, SessionID: d.entry.SessionID, Status: "idle"})
	}
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry { return entries }, http.DefaultClient)
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := testWebConfig(t, hubcore.WebConfig{HubID: "hub-test", PeerMessaging: true, Roster: hubcore.NewRosterWithEntries(append(roster, others...)...)})
	owner := &sessionOperations{cfg: cfg, sources: sources, hubID: "hub-test", resolve: NewWebServer(cfg).resolveTopLevelSessionRef}
	owner.navigation = newTestNavigationService(t, newTestNavigationSource(peerEpoch))
	owner.install()
	// A running hub retains a relay to every daemon, which keeps its binding live.
	for _, d := range daemons {
		ref, err := appwire.ParseRef(d.entry.WorkspaceRef)
		if err != nil {
			t.Fatal(err)
		}
		lease, err := source.AcquireRelaySession(ref)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(lease.Close)
		read, err := lease.Read(t.Context(), appwire.ThreadReadParams{Ref: d.entry.WorkspaceRef, Subscribe: true})
		if err != nil {
			t.Fatal(err)
		}
		if !read.Handoff.Commit() {
			t.Fatal("initial relay snapshot was not committed")
		}
	}
	return owner
}

// forwardingAdapter answers every turn by messaging the same session, then ends
// the turn.
type forwardingAdapter struct{ to string }

func (*forwardingAdapter) Name() string { return "openai" }
func (*forwardingAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *forwardingAdapter) Complete(_ context.Context, r llm.Request) (llm.Response, error) {
	if len(r.Tools) == 0 {
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "Loop"}}}}, nil
	}
	for _, part := range r.Messages[len(r.Messages)-1].Content {
		if part.ToolResult != nil {
			return activityRelayTool("communicate", map[string]any{"content": "done", "next": "send_and_end_turn"}), nil
		}
	}
	return activityRelayTool("delegate_send", map[string]any{"to": a.to, "content": "your turn"}), nil
}

// Sessions that always answer each other keep exchanging without their
// users: no exchange limit ends the conversation, so the twelfth message is
// delivered like the first, however many sessions it passes through.
func TestSessionMessageNoExchangeLimit(t *testing.T) {
	t.Parallel()
	const want = 12
	for _, size := range []int{2, 3} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			delivered := 0
			var woken []*agent.Session
			adapters := make([]*forwardingAdapter, size)
			daemons := make([]messageDaemon, size)
			for i := range daemons {
				adapters[i] = &forwardingAdapter{}
				daemons[i] = startMessageDaemon(t, adapters[i], func(s *agent.Session, m agent.PeerMessage) (appwire.SessionMessageDelivery, error) {
					delivered++
					woken = append(woken, s)
					return s.AcceptPeerMessage(m)
				})
			}
			for i := range adapters {
				adapters[i].to = daemons[(i+1)%size].entry.WorkspaceRef
			}
			newMessageOperations(t, daemons)

			if _, err := daemons[0].session.ProcessInput(ctx, "start", nil); err != nil {
				t.Fatal(err)
			}
			for len(woken) > 0 && delivered < want {
				next := woken[0]
				woken = woken[1:]
				if _, _, err := next.ProcessPendingUserInput(ctx, nil); err != nil {
					t.Fatal(err)
				}
			}
			if delivered != want {
				t.Fatalf("delivered %d messages, want the exchange to continue through %d", delivered, want)
			}
		})
	}
}

// delegatingForwardAdapter routes each incoming peer message through an
// existing subagent (EntryDelegateAttention -> parent EntryNotification)
// before replying to its peer, exercising autonomous subagent ping-pong.
type delegatingForwardAdapter struct {
	parentID     string
	to           string
	childID      string
	forwardTurns atomic.Int64
}

func (*delegatingForwardAdapter) Name() string { return "openai" }
func (*delegatingForwardAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *delegatingForwardAdapter) Complete(_ context.Context, r llm.Request) (llm.Response, error) {
	if len(r.Tools) == 0 {
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "Loop"}}}}, nil
	}
	if r.SessionID != a.parentID {
		for _, part := range r.Messages[len(r.Messages)-1].Content {
			if part.ToolResult != nil {
				return activityRelayTool("communicate", map[string]any{"content": "done", "next": "send_and_end_turn"}), nil
			}
		}
		return activityRelayTool("communicate", map[string]any{"content": "helper checked", "next": "send_and_end_turn"}), nil
	}
	last := r.Messages[len(r.Messages)-1]
	for _, part := range last.Content {
		if part.ToolResult != nil {
			if part.ToolResult.Name == "delegate" || (part.ToolResult.Name == "delegate_send" && strings.HasPrefix(a.childID, "dlg_") && !strings.Contains(fmt.Sprint(part.ToolResult.Content), "delivery")) {
				return activityRelayTool("communicate", map[string]any{"content": "waiting on helper", "next": "log_quietly_and_end_turn"}), nil
			}
			return activityRelayTool("communicate", map[string]any{"content": "done", "next": "send_and_end_turn"}), nil
		}
	}
	text := last.Text()
	if strings.Contains(text, "spawn helper") {
		return activityRelayTool("delegate", map[string]any{"prompt": "stand by", "delegation_allowance": 0}), nil
	}
	if strings.Contains(text, "ready") {
		return activityRelayTool("communicate", map[string]any{"content": "ready", "next": "send_and_end_turn"}), nil
	}
	if strings.Contains(text, "<agent-peer-message") {
		return activityRelayTool("delegate_send", map[string]any{"to": a.childID, "content": "check", "max_wait_ms": 0}), nil
	}
	a.forwardTurns.Add(1)
	return activityRelayTool("delegate_send", map[string]any{"to": a.to, "content": "your turn"}), nil
}

// goalForwardAdapter finishes the peer-message carrier turn and sends its peer
// reply on the subsequent autonomous goal continuation turn.
type goalForwardAdapter struct{ to string }

func (*goalForwardAdapter) Name() string { return "openai" }
func (*goalForwardAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *goalForwardAdapter) Complete(_ context.Context, r llm.Request) (llm.Response, error) {
	if len(r.Tools) == 0 {
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "Loop"}}}}, nil
	}
	last := r.Messages[len(r.Messages)-1]
	for _, part := range last.Content {
		if part.ToolResult != nil {
			return activityRelayTool("communicate", map[string]any{"content": "waiting on peer", "next": "send_and_await_answer"}), nil
		}
	}
	if strings.Contains(last.Text(), "<agent-peer-message") {
		return activityRelayTool("communicate", map[string]any{"content": "noted peer message", "next": "send_and_end_turn"}), nil
	}
	return activityRelayTool("delegate_send", map[string]any{"to": a.to, "content": "your turn"}), nil
}

// An exchange also continues without its users across delegate wakeups and goal
// continuations: none of them ends it at ten messages.
func TestSessionMessageLoopAcrossAutonomousTurnsHasNoExchangeLimit(t *testing.T) {
	t.Parallel()
	const want = 12
	t.Run("delegate attention and notification wakeups", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		delivered := 0
		var peerWoken []*agent.Session
		notifyCh := make(chan struct{}, 32)
		leftAdapter := &forwardingAdapter{}
		rightAdapter := &delegatingForwardAdapter{}
		left := startMessageDaemon(t, leftAdapter, func(s *agent.Session, m agent.PeerMessage) (appwire.SessionMessageDelivery, error) {
			delivered++
			peerWoken = append(peerWoken, s)
			return s.AcceptPeerMessage(m)
		})
		right := startMessageDaemon(t, rightAdapter, func(s *agent.Session, m agent.PeerMessage) (appwire.SessionMessageDelivery, error) {
			delivered++
			peerWoken = append(peerWoken, s)
			return s.AcceptPeerMessage(m)
		})
		// Keep pending peer-input wakes off notifyCh so notifyCh fires only for
		// delegate attention completions.
		right.session.SetPendingUserInputWakeFunc(func() {})
		right.session.SetNotifyFunc(func() {
			select {
			case notifyCh <- struct{}{}:
			default:
			}
		})
		rightAdapter.parentID = right.session.ID()
		leftAdapter.to = right.entry.WorkspaceRef
		rightAdapter.to = left.entry.WorkspaceRef
		newMessageOperations(t, []messageDaemon{left, right})

		if _, err := right.session.ProcessInput(ctx, "spawn helper", nil); err != nil {
			t.Fatal(err)
		}
		page, err := right.session.ListActivityDelegates(ctx, appwire.SessionActivityListParams{Ref: right.entry.WorkspaceRef})
		if err != nil || len(page.Delegates) != 1 {
			t.Fatalf("ListActivityDelegates = %+v, %v", page, err)
		}
		rightAdapter.childID = page.Delegates[0].DelegateID
		select {
		case <-notifyCh:
		case <-ctx.Done():
			t.Fatal("timed out waiting for initial helper completion")
		}
		if _, err := right.session.ProcessInput(ctx, "ready", nil); err != nil {
			t.Fatal(err)
		}
		for len(notifyCh) > 0 {
			<-notifyCh
		}

		if _, err := left.session.ProcessInput(ctx, "start", nil); err != nil {
			t.Fatal(err)
		}
		for steps := 0; steps < 4*want && len(peerWoken) > 0 && delivered < want; steps++ {
			next := peerWoken[0]
			peerWoken = peerWoken[1:]
			// Capture before ProcessPendingUserInput so a fast child completion
			// handled before it returns does not leave this loop waiting forever.
			beforeForward := rightAdapter.forwardTurns.Load()
			if _, _, err := next.ProcessPendingUserInput(ctx, nil); err != nil {
				t.Fatal(err)
			}
			if next == right.session && delivered < want {
				for rightAdapter.forwardTurns.Load() == beforeForward {
					select {
					case <-notifyCh:
					case <-ctx.Done():
						t.Fatalf("timed out waiting for subagent attention completion wake (delivered=%d before=%d got=%d)", delivered, beforeForward, rightAdapter.forwardTurns.Load())
					}
					if _, err := right.session.ProcessInputKind(ctx, "", nil, agent.EntryNotification); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
		if delivered < want {
			t.Fatalf("delivered %d messages across delegate wakeups, want the exchange to continue through %d", delivered, want)
		}
	})

	t.Run("goal continuation turns", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		delivered := 0
		var peerWoken []*agent.Session
		leftAdapter := &forwardingAdapter{}
		rightAdapter := &goalForwardAdapter{}
		left := startMessageDaemon(t, leftAdapter, func(s *agent.Session, m agent.PeerMessage) (appwire.SessionMessageDelivery, error) {
			delivered++
			peerWoken = append(peerWoken, s)
			return s.AcceptPeerMessage(m)
		})
		right := startMessageDaemon(t, rightAdapter, func(s *agent.Session, m agent.PeerMessage) (appwire.SessionMessageDelivery, error) {
			delivered++
			peerWoken = append(peerWoken, s)
			return s.AcceptPeerMessage(m)
		})
		leftAdapter.to = right.entry.WorkspaceRef
		rightAdapter.to = left.entry.WorkspaceRef
		newMessageOperations(t, []messageDaemon{left, right})
		if _, err := right.session.SetGoal(ctx, "coordinate with left"); err != nil {
			t.Fatal(err)
		}

		if _, err := left.session.ProcessInput(ctx, "start", nil); err != nil {
			t.Fatal(err)
		}
		for steps := 0; steps < 4*want && len(peerWoken) > 0 && delivered < want; steps++ {
			next := peerWoken[0]
			peerWoken = peerWoken[1:]
			if _, _, err := next.ProcessPendingUserInput(ctx, nil); err != nil {
				t.Fatal(err)
			}
		}
		if delivered < want {
			t.Fatalf("delivered %d messages across goal continuations, want the exchange to continue through %d", delivered, want)
		}
	})
}

func (h *messageHub) send(t *testing.T, request appwire.SessionMessageRequest) (*appwire.SessionMessageResponse, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	return h.sendInContext(ctx, request)
}

// sendInContext sends a request under a context the caller controls, so a
// test can end the send before every receiver was tried.
func (h *messageHub) sendInContext(ctx context.Context, request appwire.SessionMessageRequest) (*appwire.SessionMessageResponse, error) {
	caller := h.caller
	if caller == "" {
		caller = "local:caller"
	}
	callerID := strings.TrimPrefix(caller, "local:")
	ctx = context.WithValue(ctx, sessionBindingContextKey{}, appwire.SessionBinding{Ref: caller, InstanceID: callerID, BindingID: callerID + "-binding"})
	response, err := h.owner.Invoke(ctx, appwire.ManagerView{Ref: caller}, appwire.SessionOperationRequest{Message: &request})
	return response.Message, err
}

func TestSessionMessageNamesTheAuthenticatedSender(t *testing.T) {
	t.Parallel()
	h := newMessageHub(t)
	got, err := h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "m1", Text: "Are you touching the parser?"})
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Delivery != appwire.SessionMessageWoken || got.MessageID != "m1" {
		t.Fatalf("receipt = %+v", got)
	}
	if len(h.delivered) != 1 {
		t.Fatalf("delivered = %+v", h.delivered)
	}
	m := h.delivered[0]
	if m.FromRef != "local:caller" || m.FromName != "caller" || m.FromProject != "caller" || m.Text != "Are you touching the parser?" {
		t.Fatalf("message = %+v", m)
	}
	if n := provenance.SessionMessages(m.Provenance); n != 1 {
		t.Fatalf("lineage holds %d messages, want this one", n)
	}
}

func TestSessionMessageRefusals(t *testing.T) {
	t.Parallel()
	crashed := peerEntry(2, "crashed")
	crashed.Crashed = true
	parent := peerEntry(3, "parent")
	parent.RunningSubagentIDs = []string{"child"}
	h := newMessageHub(t, crashed, parent, peerEntry(4, "archived"))
	archive := hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db"))
	if err := archive.Set("", "session", "archived", true, time.Now()); err != nil {
		t.Fatal(err)
	}
	h.owner.cfg.Archive = archive

	for name, request := range map[string]appwire.SessionMessageRequest{
		"itself":       {Ref: "local:caller"},
		"delegate":     {Ref: "local:child"},
		"unknown":      {Ref: "local:nobody"},
		"crashed":      {Ref: "local:crashed"},
		"archived":     {Ref: "local:archived"},
		"another host": {Ref: "elsewhere:session"},
		"not a ref":    {Ref: "nonsense"},
		"no text":      {Ref: h.receiver, Text: " \n"},
		"too long":     {Ref: h.receiver, Text: strings.Repeat("x", maxSessionMessageBytes+1)},
	} {
		request.ClientMutationID = name
		if request.Text == "" {
			request.Text = "hello"
		}
		if _, err := h.send(t, request); err == nil {
			t.Errorf("%s: message accepted", name)
		}
	}
	if _, err := h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, Text: "hello"}); err == nil {
		t.Error("a message without an ID was accepted")
	}
	h.owner.cfg.PeerMessaging = false
	if _, err := h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "off", Text: "hello"}); err == nil {
		t.Error("message accepted with the hub switch off")
	}
	if len(h.delivered) != 0 {
		t.Fatalf("refused messages were delivered: %+v", h.delivered)
	}
}

// The facts the hub sets between hubs, a project delivery's flag and the
// instance a listing named, are refused on a session's own request before
// anything is admitted or recorded: neither can lift a message out of the
// sender's rate window.
func TestSessionMessageRefusesHubOnlyDeliveryFacts(t *testing.T) {
	t.Parallel()
	h := newMessageHub(t)
	instance := strings.TrimPrefix(h.receiver, "local:")
	for name, request := range map[string]appwire.SessionMessageRequest{
		"project delivery": {Ref: h.receiver, ClientMutationID: "d1", Text: "hello", ProjectDelivery: true, InstanceID: instance},
		"instance ID":      {Ref: h.receiver, ClientMutationID: "d2", Text: "hello", InstanceID: instance},
	} {
		if _, err := h.send(t, request); err == nil {
			t.Errorf("%s: a session's request carrying hub-only facts was accepted", name)
		}
		if _, recorded := h.owner.messageRates.lookup(request.ClientMutationID); recorded {
			t.Errorf("%s: the request left a delivery record", name)
		}
	}
	if len(h.delivered) != 0 {
		t.Fatalf("the refused requests were delivered: %+v", h.delivered)
	}
	if n := len(h.owner.messageRates.sent["local:caller"]); n != 0 {
		t.Fatalf("the refused requests left %d messages in the sender's window, want none", n)
	}
	if _, err := h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "direct", Text: "hello"}); err != nil {
		t.Fatalf("a direct message after the refusals: %v", err)
	}
	if n := len(h.owner.messageRates.sent["local:caller"]); n != 1 {
		t.Errorf("the sender's window holds %d messages, want the direct message alone", n)
	}
}

// A sender whose every message has left the window is forgotten when a
// delivery is recorded, together with the record of its project send; a
// sender with a message still inside the window, and a delivery recorded
// inside it, are kept.
func TestSessionMessageRatesSweepForgetsAnExpiredSender(t *testing.T) {
	t.Parallel()
	now := peerEpoch
	rates := &sessionMessageRates{now: func() time.Time { return now }}
	rates.admit("local:gone", "m1")
	rates.recordProjectSend("local:gone", "m1", projectSendRecord{Text: "The build is red on main."})
	now = now.Add(sessionMessageWindow + time.Second)
	rates.admit("local:recent", "r1")

	rates.record(deliveryRecord{ID: "d1"})

	if gone, kept := rates.sent["local:gone"]; kept {
		t.Fatalf("the expired sender's record survived the sweep: %+v", gone)
	}
	if recent, kept := rates.sent["local:recent"]; !kept || len(recent) != 1 {
		t.Fatalf("the recent sender's record = %+v, %v, want its one message", recent, kept)
	}
	if rec, ok := rates.lookup("d1"); !ok || rec.ID != "d1" {
		t.Fatalf("a delivery recorded inside the window = %+v, %v, want it kept", rec, ok)
	}
}

// A hub that has delivered nothing to its own sessions still sweeps once a
// window when it admits a send, so a sender whose every message has left the
// window is forgotten there too.
func TestSessionMessageRatesSweepOnASendingHub(t *testing.T) {
	t.Parallel()
	now := peerEpoch
	rates := &sessionMessageRates{now: func() time.Time { return now }}
	rates.admit("local:gone", "m1")
	rates.recordProjectSend("local:gone", "m1", projectSendRecord{Text: "The build is red on main."})
	now = now.Add(sessionMessageWindow + time.Second)

	if _, admitted := rates.admit("local:other", "r1"); !admitted {
		t.Fatal("another sender's send was refused")
	}

	if gone, kept := rates.sent["local:gone"]; kept {
		t.Fatalf("the expired sender's record survived the sweep: %+v", gone)
	}
	if recent, kept := rates.sent["local:other"]; !kept || len(recent) != 1 {
		t.Fatalf("the sender just admitted = %+v, %v, want its one message", recent, kept)
	}
}

func TestSessionMessageRateLimit(t *testing.T) {
	t.Parallel()
	h := newMessageHub(t)
	now := peerEpoch
	h.owner.messageRates.now = func() time.Time { return now }
	send := func(id string) error {
		_, err := h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: id, Text: "hello"})
		return err
	}
	for n := range maxSessionMessagesPerWindow {
		if err := send(fmt.Sprintf("m%d", n)); err != nil {
			t.Fatalf("message %d: %v", n, err)
		}
	}
	if err := send("one-too-many"); err == nil {
		t.Fatal("a message past the rate limit was accepted")
	}
	if err := send("m0"); err != nil {
		t.Fatalf("a retry was counted as a new message: %v", err)
	}
	now = now.Add(sessionMessageWindow + time.Second)
	if err := send("later"); err != nil {
		t.Fatalf("message after the window: %v", err)
	}
}

func TestRefusedSessionMessagesLeaveTheRateLimitAlone(t *testing.T) {
	t.Parallel()
	h := newMessageHub(t)
	send := func(id string) error {
		_, err := h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: id, Text: "hello"})
		return err
	}
	for n := range maxSessionMessagesPerWindow {
		id := fmt.Sprintf("refused-%d", n)
		h.answer = appwire.TargetBusy("backlog").NotAccepted(id)
		if err := send(id); err == nil {
			t.Fatal("the receiver's refusal was lost")
		}
	}
	h.answer = nil
	if err := send("accepted"); err != nil {
		t.Fatalf("refused messages used up the sender's window: %v", err)
	}

	// An unknown outcome may have been delivered, so it still counts.
	h.answer = appwire.InternalError("receipt lost")
	for n := range maxSessionMessagesPerWindow - 1 {
		if err := send(fmt.Sprintf("unknown-%d", n)); err == nil {
			t.Fatal("the lost receipt was reported as delivered")
		}
	}
	h.answer = nil
	if err := send("one-too-many"); err == nil {
		t.Fatal("uncertain messages did not count toward the rate limit")
	}
}

// A receiver missing from the roster at the first send, as an exited one is, is
// pinned to the instance that send reaches.
func TestSessionMessagePinsAReceiverTheRosterDidNotName(t *testing.T) {
	t.Parallel()
	h := newMessageHub(t)
	h.owner.resolve = func(context.Context, string) (pinSession, error) { return pinSession{}, nil }
	h.owner.cfg.Roster = hubcore.NewRosterWithEntries(peerEntry(1, "caller"))
	h.answer = appwire.InternalError("receipt lost")
	if _, err := h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "m1", Text: "hello"}); err == nil || len(h.delivered) != 1 {
		t.Fatalf("err = %v, delivered = %+v, want one delivery with its receipt lost", err, h.delivered)
	}
	pinned := h.owner.messageRates.pin("local:caller", "m1", "replacement")
	if want := strings.TrimPrefix(h.receiver, "local:"); pinned != want {
		t.Fatalf("retry goes to %q, want %q", pinned, want)
	}
}

func TestSessionMessageResumesAnExitedSession(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionID := buildRPCParentSessionWithWorkingDir(t, filepath.Join(root, "projects", "project-past-0000000000"), t.TempDir())
	h := newMessageHub(t)
	h.owner.cfg.Past = newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	h.owner.cfg.RunDir = t.TempDir()
	resumed := ""
	h.owner.cfg.Spawner = &fakeRPCSpawner{resume: func(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
		resumed = req.SessionID
		return rendezvous.Entry{}, nil
	}}
	// Archiving by age would refuse this old fixture before it is resumed.
	archive := hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db"))
	if err := archive.Set("", "session", sessionID, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	h.owner.cfg.Archive = archive
	h.owner.resolve = NewWebServer(h.owner.cfg).resolveTopLevelSessionRef

	// The spawner publishes no daemon, so only the resume is observable.
	if _, err := h.send(t, appwire.SessionMessageRequest{Ref: "local:" + sessionID, ClientMutationID: "m1", Text: "hello"}); err == nil {
		t.Fatal("message accepted with no daemon to take it")
	}
	if resumed != sessionID {
		t.Fatalf("resumed %q, want the exited session", resumed)
	}
}

// A running session can be archived by age or with its project, neither of
// which its roster entry records.
func TestSessionMessageRefusesALiveSessionArchivedOutsideTheRoster(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const project = "project-past-0000000000"
	filed := buildRPCParentSessionWithWorkingDir(t, filepath.Join(root, "projects", project), t.TempDir())
	byProject := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	projectArchived := hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db"))
	if err := projectArchived.Set("", "project", project, true, time.Now()); err != nil {
		t.Fatal(err)
	}
	idle, recent := identifier.MustNewSessionID(), identifier.MustNewSessionID()
	byAge := hubcore.NewPastIndex("")
	byAge.SeedForTest([]schema.SessionMeta{{ID: idle, UpdatedAt: time.Now().AddDate(-1, 0, 0)}, {ID: recent, UpdatedAt: time.Now()}})

	for name, tc := range map[string]struct {
		sessionID string
		past      *hubcore.PastIndex
		archive   *hubcore.ArchiveStore
		refused   bool
	}{
		"by project":           {filed, byProject, projectArchived, true},
		"project not archived": {filed, byProject, nil, false},
		"by age":               {idle, byAge, nil, true},
		"recently active":      {recent, byAge, nil, false},
	} {
		h := newMessageHub(t, peerEntry(2, tc.sessionID))
		h.owner.cfg.Past, h.owner.cfg.Archive = tc.past, tc.archive
		_, err := h.owner.admitSessionMessage(t.Context(), appwire.ManagerView{Ref: "local:caller"}, appwire.SessionMessageRequest{Ref: "local:" + tc.sessionID, ClientMutationID: "m1", Text: "hello"})
		if refused := err != nil; refused != tc.refused {
			t.Errorf("%s: refused = %t (%v), want %t", name, refused, err, tc.refused)
		}
	}
}

// A Clear gives a ref a new session, so the ref's own ID no longer names what
// is running.
func TestSessionMessageFollowsAClearedSession(t *testing.T) {
	t.Parallel()
	h := newMessageHub(t)
	workspace := func(sessionID string) hubcore.LiveEntry {
		entry := peerEntry(2, sessionID)
		entry.WorkspaceRef = "local:original"
		return entry
	}
	h.owner.resolve = func(context.Context, string) (pinSession, error) { return pinSession{}, nil }
	admit := func(id string) error {
		_, err := h.owner.admitSessionMessage(t.Context(), appwire.ManagerView{Ref: "local:caller"}, appwire.SessionMessageRequest{Ref: "local:original", ClientMutationID: id, Text: "hello"})
		return err
	}
	h.owner.cfg.Roster = hubcore.NewRosterWithEntries(workspace("second"))
	if err := admit("m1"); err != nil {
		t.Fatalf("replacement session refused: %v", err)
	}
	archive := hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db"))
	if err := archive.Set("", "session", "second", true, time.Now()); err != nil {
		t.Fatal(err)
	}
	h.owner.cfg.Archive = archive
	if err := admit("m2"); err == nil {
		t.Fatal("an archived replacement session was messaged")
	}
}

func TestSessionMessageRetryNeverReachesAReplacement(t *testing.T) {
	t.Parallel()
	h := newMessageHub(t)
	h.owner.messageRates.admit("local:caller", "m1")
	h.owner.messageRates.pin("local:caller", "m1", "replaced")
	if _, err := h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "m1", Text: "hello"}); err == nil || len(h.delivered) != 0 {
		t.Fatalf("err = %v, delivered = %+v, want the retry refused", err, h.delivered)
	}
}

// archiveReceiver archives the hub's receiver by session, the way a running
// session is archived outside the roster.
func archiveReceiver(t *testing.T, h *messageHub) {
	t.Helper()
	archive := hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db"))
	if err := archive.Set("", "session", strings.TrimPrefix(h.receiver, "local:"), true, time.Now()); err != nil {
		t.Fatal(err)
	}
	h.owner.cfg.Archive = archive
}

// messageOutcome reads the mutation outcome a refused delivery carries.
func messageOutcome(err error) appwire.MutationOutcome {
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		return ""
	}
	data, _ := appwire.DecodedErrorData(wire.Data)
	return data.MutationOutcome
}

// A delivery this hub has already answered is answered again from its record
// before any admission check: a retry after the receiver was archived gets the
// first answer and nothing is delivered twice.
func TestSessionMessageKnownDeliveryAnswersFromRecordBeforeAdmission(t *testing.T) {
	t.Parallel()
	h := newMessageHub(t)
	request := appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "m1", Text: "hello"}
	first, err := h.send(t, request)
	if err != nil {
		t.Fatal(err)
	}
	archiveReceiver(t, h)
	again, err := h.send(t, request)
	if err != nil {
		t.Fatalf("retry after the receiver was archived: %v", err)
	}
	if *again != *first {
		t.Fatalf("retry answered %+v, want the first answer %+v", again, first)
	}
	if len(h.delivered) != 1 {
		t.Fatalf("delivered %+v, want the message once", h.delivered)
	}
}

// A retry of a known message ID that omits its text asks for the recorded
// message again: the receiver gets nothing a second time and the retry brings
// back the first receipt, while text that differs from the recorded text is
// refused.
func TestSessionMessageKnownIDReplaysRecordedTextWhenOmitted(t *testing.T) {
	t.Parallel()
	h := newMessageHub(t)
	first, err := h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "m1", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	again, err := h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "m1"})
	if err != nil || *again != *first {
		t.Fatalf("a retry without text = %+v, %v, want the first answer %+v", again, err, first)
	}
	if len(h.delivered) != 1 {
		t.Fatalf("delivered %+v, want the message once", h.delivered)
	}
	_, err = h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "m1", Text: "goodbye"})
	if outcome := messageOutcome(err); err == nil || outcome != appwire.MutationOutcomeNotAccepted {
		t.Errorf("a retry with different text: outcome %q (%v), want a definite refusal", outcome, err)
	}
}

// A retry of a known message ID is answered from the record only when it is
// the same message: one with different text, or from another sender, is refused
// and the receiver sees nothing new.
func TestSessionMessageKnownIDRefusesADifferentMessage(t *testing.T) {
	t.Parallel()
	h := newMessageHub(t)
	first, err := h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "m1", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "m1", Text: "goodbye"})
	if outcome := messageOutcome(err); err == nil || outcome != appwire.MutationOutcomeNotAccepted {
		t.Errorf("a retry with different text: outcome %q (%v), want a definite refusal", outcome, err)
	}
	_, err = h.owner.deliverMessage(t.Context(), appwire.SessionMessageSender{Ref: "other:caller", Name: "other"}, "", appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "m1", Text: "hello"})
	if outcome := messageOutcome(err); err == nil || outcome != appwire.MutationOutcomeNotAccepted {
		t.Errorf("a retry from another sender: outcome %q (%v), want a definite refusal", outcome, err)
	}
	again, err := h.send(t, appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "m1", Text: "hello"})
	if err != nil || *again != *first {
		t.Fatalf("the same message again = %+v, %v, want the first answer %+v", again, err, first)
	}
	if len(h.delivered) != 1 {
		t.Fatalf("delivered %+v, want the message once", h.delivered)
	}
}

// A delivery whose outcome is unknown may have been delivered, so a retry keeps
// that uncertainty when the receiver can no longer take it.
func TestSessionMessageUnknownOutcomeIsNotDowngraded(t *testing.T) {
	t.Parallel()
	h := newMessageHub(t)
	h.answer = appwire.InternalError("receipt lost")
	request := appwire.SessionMessageRequest{Ref: h.receiver, ClientMutationID: "m1", Text: "hello"}
	if _, err := h.send(t, request); err == nil || len(h.delivered) != 1 {
		t.Fatalf("err = %v, delivered = %+v, want one delivery whose receipt was lost", err, h.delivered)
	}
	archiveReceiver(t, h)
	_, err := h.send(t, request)
	if outcome := messageOutcome(err); err == nil || outcome != appwire.MutationOutcomeUnknown {
		t.Fatalf("retry outcome = %q (%v), want the first attempt's unknown outcome", outcome, err)
	}
	if len(h.delivered) != 1 {
		t.Fatalf("delivered %+v, want the message once", h.delivered)
	}
}

// A project delivery is charged once, at the sending hub: a receiving hub
// delivers any number of them without touching the sender's window.
func TestProjectDeliveryNotCountedAtReceivingHub(t *testing.T) {
	t.Parallel()
	h := newMessageHub(t)
	sender := appwire.SessionMessageSender{Ref: "controller-id:caller", Name: "caller", Project: "caller"}
	instance := strings.TrimPrefix(h.receiver, "local:")
	const deliveries = maxSessionMessagesPerWindow + 5
	for n := range deliveries {
		receipt, err := h.owner.deliverMessage(t.Context(), sender, "", appwire.SessionMessageRequest{
			Ref: h.receiver, ClientMutationID: fmt.Sprintf("delivery-%d", n), Text: "hello", ProjectDelivery: true, InstanceID: instance,
		})
		if err != nil || receipt.Delivery != appwire.SessionMessageWoken {
			t.Fatalf("project delivery %d = %+v, %v", n, receipt, err)
		}
	}
	if len(h.delivered) != deliveries {
		t.Fatalf("delivered %d, want every project delivery", len(h.delivered))
	}
	// The whole window is still the sender's: twenty direct messages fit.
	for n := range maxSessionMessagesPerWindow {
		if _, err := h.owner.deliverMessage(t.Context(), sender, "", appwire.SessionMessageRequest{
			Ref: h.receiver, ClientMutationID: fmt.Sprintf("direct-%d", n), Text: "hello",
		}); err != nil {
			t.Fatalf("direct message %d after the project deliveries: %v", n, err)
		}
	}
}

// A project delivery reaches a running session alone: an exited receiver is
// refused as not running and nothing starts for it, and a receiver whose
// listed instance a Clear has replaced is refused without the replacement
// session seeing the message.
func TestProjectDeliveryDoesNotResumeAndPinsInstance(t *testing.T) {
	t.Parallel()
	sender := appwire.SessionMessageSender{Ref: "controller-id:caller", Name: "caller", Project: "caller"}

	t.Run("exited receiver", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		sessionID := buildRPCParentSessionWithWorkingDir(t, filepath.Join(root, "projects", "project-past-0000000000"), t.TempDir())
		h := newMessageHub(t)
		h.owner.cfg.Past = newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
		h.owner.cfg.RunDir = t.TempDir()
		resumed := ""
		h.owner.cfg.Spawner = &fakeRPCSpawner{resume: func(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
			resumed = req.SessionID
			return rendezvous.Entry{}, nil
		}}
		// Archiving by age would refuse this old fixture before its state is read.
		archive := hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "archive.db"))
		if err := archive.Set("", "session", sessionID, false, time.Now()); err != nil {
			t.Fatal(err)
		}
		h.owner.cfg.Archive = archive
		h.owner.resolve = NewWebServer(h.owner.cfg).resolveTopLevelSessionRef

		_, err := h.owner.deliverMessage(t.Context(), sender, "", appwire.SessionMessageRequest{
			Ref: "local:" + sessionID, ClientMutationID: "d1", Text: "hello", ProjectDelivery: true, InstanceID: sessionID,
		})
		if outcome := messageOutcome(err); outcome != appwire.MutationOutcomeNotAccepted {
			t.Errorf("delivery to an exited session: outcome %q (%v), want a refusal", outcome, err)
		}
		if resumed != "" {
			t.Fatalf("resumed %q, want nothing started for a project delivery", resumed)
		}
	})

	t.Run("cleared receiver", func(t *testing.T) {
		t.Parallel()
		h := newMessageHub(t)
		_, err := h.owner.deliverMessage(t.Context(), sender, "", appwire.SessionMessageRequest{
			Ref: h.receiver, ClientMutationID: "d2", Text: "hello", ProjectDelivery: true, InstanceID: "listed-before-the-clear",
		})
		if outcome := messageOutcome(err); outcome != appwire.MutationOutcomeNotAccepted {
			t.Errorf("delivery to a replaced instance: outcome %q (%v), want a refusal", outcome, err)
		}
		if len(h.delivered) != 0 {
			t.Fatalf("the replacement session received %+v", h.delivered)
		}
	})
}
