package hub

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
)

// connectHubs attaches host to controller over a real connection, the way the
// controller's SSH bridge does. The controller knows the host as name.
func connectHubs(t *testing.T, controller *sessionOperations, controllerID string, host *sessionOperations, name string) *appwire.Client {
	t.Helper()
	return connectHubReporting(t, controller, controllerID, host, name, name+"-id")
}

// connectHubReporting is connectHubs with the ID the host's hub reports.
func connectHubReporting(t *testing.T, controller *sessionOperations, controllerID string, host *sessionOperations, name, hostID string) *appwire.Client {
	t.Helper()
	server := appserver.NewServer(appserver.ServerConfig{Features: appwire.FeatureSet{SessionTools: true}})
	host.server, host.hubID = server, hostID
	host.registerPeerHubs()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		server.ServeWebSocket(w, r.WithContext(withHostRoutingOrigin(r.Context(), hostRoutingOriginBridge)))
	}))
	t.Cleanup(upstream.Close)
	transport, err := appwire.DialWebSocketWithHeaders(t.Context(), "ws"+strings.TrimPrefix(upstream.URL, "http"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := appwire.NewClient(transport)
	t.Cleanup(func() { _ = client.Close() })
	client.SetSessionTools(appwire.SessionBinding{HubID: controllerID, BindingID: controllerID}, controller.hubPeer(name))
	client.Start(context.WithoutCancel(t.Context()))
	if _, err := client.Initialize(t.Context(), appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.IdentifySessionToolsPeer(t.Context(), appwire.SessionToolsPeerParams{HubID: controllerID}); err != nil {
		t.Fatal(err)
	}
	addRemoteHost(controller, name, client)
	return client
}

// addRemoteHost configures a host. A nil client is one that is not attached.
func addRemoteHost(controller *sessionOperations, name string, client *appwire.Client) {
	source := appsource.NewRemoteHubSource(name, nil, nil)
	source.SetHostClientIfAttached(func(string) (*appwire.Client, bool) { return client, client != nil })
	controller.sources.Add(source)
}

func listedRefs(t *testing.T, owner *sessionOperations, caller string, request appwire.SessionPeersRequest) ([]string, appwire.SessionPeersResponse) {
	t.Helper()
	response, err := owner.peers(t.Context(), appwire.ManagerView{Ref: caller}, request)
	if err != nil {
		t.Fatal(err)
	}
	var refs []string
	for _, peer := range response.Peers {
		refs = append(refs, peer.Ref)
	}
	return refs, response
}

func TestPeersCrossConnectedHubsBothWays(t *testing.T) {
	t.Parallel()
	controller, host, other := newMessageHub(t), newMessageHub(t), newMessageHub(t)
	connectHubs(t, controller.owner, "controller-id", host.owner, "alpha")
	connectHubs(t, controller.owner, "controller-id", other.owner, "beta")
	addRemoteHost(controller.owner, "dormant", nil)
	across := func(source, ref string) string { return source + strings.TrimPrefix(ref, "local") }

	refs, page := listedRefs(t, controller.owner, "local:caller", appwire.SessionPeersRequest{})
	for _, want := range []string{controller.receiver, "alpha:caller", across("alpha", host.receiver), "beta:caller", across("beta", other.receiver)} {
		if !slices.Contains(refs, want) {
			t.Errorf("controller lists %v, missing %q", refs, want)
		}
	}
	if len(refs) != 5 || !slices.Equal(page.Unreachable, []string{"dormant"}) {
		t.Errorf("controller lists %v, unreachable %v", refs, page.Unreachable)
	}

	// A host sees the controller's own sessions and never another host's.
	refs, _ = listedRefs(t, host.owner, "local:caller", appwire.SessionPeersRequest{})
	slices.Sort(refs)
	want := []string{host.receiver, "controller-id:caller", across("controller-id", controller.receiver)}
	slices.Sort(want)
	if !slices.Equal(refs, want) {
		t.Errorf("host lists %v, want %v", refs, want)
	}

	host.owner.cfg.PeerMessaging = false
	_, page = listedRefs(t, controller.owner, "local:caller", appwire.SessionPeersRequest{})
	if !slices.Contains(page.Unreachable, "alpha") || slices.ContainsFunc(page.Peers, func(p appwire.SessionPeer) bool { return strings.HasPrefix(p.Ref, "alpha:") }) {
		t.Errorf("a host with messaging off was listed: %+v", page)
	}
}

// A session keeps its cursor across a hub restart, so one that points into a
// connected hub must not outlive the switch.
func TestPeersOffRefusesAConnectedHubsCursor(t *testing.T) {
	t.Parallel()
	controller, host := newMessageHub(t), newMessageHub(t)
	connectHubs(t, controller.owner, "controller-id", host.owner, "alpha")
	cursor, err := peersCursor{Source: "alpha"}.encode()
	if err != nil {
		t.Fatal(err)
	}
	if refs, _ := listedRefs(t, controller.owner, "local:caller", appwire.SessionPeersRequest{Cursor: cursor}); len(refs) == 0 {
		t.Fatal("the cursor reaches no sessions")
	}
	controller.owner.cfg.PeerMessaging = false
	if page, err := controller.owner.peers(t.Context(), appwire.ManagerView{Ref: "local:caller"}, appwire.SessionPeersRequest{Cursor: cursor}); err == nil {
		t.Fatalf("listed %+v with peer messaging off", page)
	}
}

func TestPeersSearchMatchesRefsAsTheyAreShown(t *testing.T) {
	t.Parallel()
	controller, host := newMessageHub(t), newMessageHub(t)
	connectHubs(t, controller.owner, "controller-id", host.owner, "alpha")
	for _, prefix := range []string{"alpha:", "local:"} {
		refs, _ := listedRefs(t, controller.owner, "local:caller", appwire.SessionPeersRequest{Search: prefix})
		if len(refs) == 0 || slices.ContainsFunc(refs, func(ref string) bool { return !strings.HasPrefix(ref, prefix) }) {
			t.Errorf("a search for %q found %v", prefix, refs)
		}
	}
}

// Clear keeps a session's ref and gives it a new session ID.
func TestPeersNameAClearedSessionByItsReplyAddress(t *testing.T) {
	t.Parallel()
	cleared := peerEntry(10, "second")
	cleared.WorkspaceRef = "local:original"
	controller, host := newMessageHub(t), newMessageHub(t, cleared)
	connectHubs(t, controller.owner, "controller-id", host.owner, "alpha")
	refs, _ := listedRefs(t, controller.owner, "local:caller", appwire.SessionPeersRequest{Search: "alpha:original"})
	if !slices.Equal(refs, []string{"alpha:original"}) {
		t.Errorf("found %v", refs)
	}
}

func TestPeersNamesAHubLostBetweenPages(t *testing.T) {
	t.Parallel()
	hub := newMessageHub(t)
	cursor, err := peersCursor{Source: "controller-id"}.encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, page := listedRefs(t, hub.owner, "local:caller", appwire.SessionPeersRequest{Cursor: cursor}); !slices.Equal(page.Unreachable, []string{"controller-id"}) {
		t.Errorf("unreachable = %v", page.Unreachable)
	}
}

func TestPeersWithNoMatchIsAnEmptyList(t *testing.T) {
	t.Parallel()
	controller, host := newMessageHub(t), newMessageHub(t)
	connectHubs(t, controller.owner, "controller-id", host.owner, "alpha")
	if _, page := listedRefs(t, controller.owner, "local:caller", appwire.SessionPeersRequest{Search: "matches nothing"}); page.Peers == nil || len(page.Peers) != 0 {
		t.Errorf("peers = %#v, want an empty list", page.Peers)
	}
}

// Two host names can lead to one machine, so one controller can hold two
// bridges to it.
func TestControllerOutlivesOneOfItsBridges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		owner := &sessionOperations{}
		first, second := &hostHubPeer{host: "first"}, &hostHubPeer{host: "second"}
		older, closeOlder := context.WithCancel(t.Context())
		newer, closeNewer := context.WithCancel(t.Context())
		defer closeOlder()
		owner.controllers.add(older, "controller-id", first)
		owner.controllers.add(newer, "controller-id", second)
		// A bridge may identify itself again, which changes nothing.
		owner.controllers.add(older, "controller-id", first)
		if live := owner.controllers.clients["controller-id"]; len(live) != 2 || live[1] != appwire.SessionHubClient(second) {
			t.Fatalf("live bridges = %+v", live)
		}
		closeNewer()
		synctest.Wait()
		if got := owner.peerHubs(); len(got) != 1 || got[0].source != "controller-id" {
			t.Fatalf("after one bridge closed: %+v", got)
		}
		closeOlder()
		synctest.Wait()
		if got := owner.peerHubs(); len(got) != 0 {
			t.Fatalf("after both bridges closed: %+v", got)
		}
	})
}

func TestPeersPagesAcrossHubsWithoutLossOrRepeats(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"alpha", strings.Repeat("h", 200)} {
		testPeersPagesAcrossHubs(t, name)
	}
}

func testPeersPagesAcrossHubs(t *testing.T, name string) {
	t.Helper()
	entries := func(first, count int) []hubcore.LiveEntry {
		var out []hubcore.LiveEntry
		for n := range count {
			entry := peerEntry(first+n, "s"+strings.Repeat("x", n))
			entry.AgentNote = strings.Repeat("n", 450)
			out = append(out, entry)
		}
		return out
	}
	controller, host := newMessageHub(t, entries(10, 20)...), newMessageHub(t, entries(10, 30)...)
	connectHubs(t, controller.owner, "controller-id", host.owner, name)
	seen := map[string]int{}
	request := appwire.SessionPeersRequest{}
	for pages := 0; ; pages++ {
		refs, page := listedRefs(t, controller.owner, "local:caller", request)
		for _, ref := range refs {
			seen[ref]++
		}
		if len(refs) == 0 || len(refs) > peersPageLimit || pages > 50 {
			t.Fatalf("page %d holds %d rows", pages, len(refs))
		}
		// The rest of job_list's 20,000 characters is room for the cursor.
		if raw, err := json.Marshal(page.Peers); err != nil || len(raw) > peersPageMaxJSONBytes {
			t.Fatalf("page %d holds %d bytes of rows, %v", pages, len(raw), err)
		}
		if page.NextCursor == "" {
			break
		}
		request.Cursor = page.NextCursor
	}
	if len(seen) != 21+32 {
		t.Errorf("saw %d sessions, want 53", len(seen))
	}
	for ref, count := range seen {
		if count != 1 {
			t.Errorf("%s listed %d times", ref, count)
		}
	}
}

func TestSessionMessageCrossesHubsAndItsReplyReturns(t *testing.T) {
	t.Parallel()
	controller, host := newMessageHub(t), newMessageHub(t)
	connectHubs(t, controller.owner, "controller-id", host.owner, "alpha")

	receipt, err := controller.send(t, appwire.SessionMessageRequest{Ref: "alpha" + strings.TrimPrefix(host.receiver, "local"), ClientMutationID: "m1", Text: "Touching the parser?"})
	if err != nil {
		t.Fatal(err)
	}
	if receipt == nil || receipt.MessageID != "m1" || receipt.Delivery != appwire.SessionMessageWoken || len(host.delivered) != 1 {
		t.Fatalf("receipt %+v, delivered %+v", receipt, host.delivered)
	}
	got := host.delivered[0]
	if got.FromRef != "controller-id:caller" || got.FromName != "caller" || got.Text != "Touching the parser?" || provenance.SessionMessages(got.Provenance) != 1 {
		t.Fatalf("host received %+v", got)
	}

	if _, err := host.send(t, appwire.SessionMessageRequest{Ref: "controller-id" + strings.TrimPrefix(controller.receiver, "local"), ClientMutationID: "r2", Text: "No", Provenance: got.Provenance}); err != nil {
		t.Fatal(err)
	}
	if len(controller.delivered) != 1 || controller.delivered[0].FromRef != "alpha:caller" || provenance.SessionMessages(controller.delivered[0].Provenance) != 2 {
		t.Fatalf("controller received %+v", controller.delivered)
	}
}

func TestSessionMessageAcrossHubsIsRefusedBeforeDelivery(t *testing.T) {
	t.Parallel()
	controller, host, other := newMessageHub(t), newMessageHub(t), newMessageHub(t)
	client := connectHubs(t, controller.owner, "controller-id", host.owner, "alpha")
	connectHubs(t, controller.owner, "controller-id", other.owner, "beta")
	addRemoteHost(controller.owner, "dormant", nil)
	receiver := func(source string, h *messageHub) string { return source + strings.TrimPrefix(h.receiver, "local") }
	refused := func(name string, from *messageHub, ref string) {
		t.Helper()
		_, err := from.send(t, appwire.SessionMessageRequest{Ref: ref, ClientMutationID: name, Text: "hello"})
		wire, ok := errors.AsType[appwire.WireError](err)
		data, _ := appwire.DecodedErrorData(wire.Data)
		if !ok || data.MutationOutcome != appwire.MutationOutcomeNotAccepted {
			t.Errorf("%s: %v, want a definite refusal", name, err)
		}
	}
	refused("unattached host", controller, "dormant:session")
	refused("unknown host", controller, "nowhere:session")
	refused("another host", host, receiver("beta", other))
	host.owner.cfg.PeerMessaging = false
	refused("receiving hub off", controller, receiver("alpha", host))
	refused("sending hub off", host, receiver("controller-id", controller))
	host.owner.cfg.PeerMessaging = true

	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := host.send(t, appwire.SessionMessageRequest{Ref: receiver("controller-id", controller), ClientMutationID: "closed", Text: "hello"}); err == nil {
		t.Error("a message crossed a closed link")
	}
	for _, h := range []*messageHub{controller, host, other} {
		if len(h.delivered) != 0 {
			t.Errorf("refused messages were delivered: %+v", h.delivered)
		}
	}
}

// A connected hub may list sessions and message them, speaking only for its own
// sessions. Everything else a Manager can do stays closed to it.
func TestConnectedHubCanOnlyListAndMessage(t *testing.T) {
	t.Parallel()
	controller := newMessageHub(t)
	peer := controller.owner.hubPeer("alpha")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	from := func(ref string) *appwire.SessionMessageSender {
		return &appwire.SessionMessageSender{Ref: ref, Name: "x"}
	}
	for name, request := range map[string]appwire.SessionOperationRequest{
		"discover":       {Discover: &appwire.ThreadListParams{}},
		"read":           {Read: &appwire.ThreadReadParams{Ref: controller.receiver}},
		"create":         {Create: &appwire.ThreadStartParams{}},
		"start":          {Start: &appwire.TurnStartParams{Ref: controller.receiver}},
		"steer":          {Steer: &appwire.TurnSteerParams{Ref: controller.receiver}},
		"unnamed sender": {Message: &appwire.SessionMessageRequest{Ref: controller.receiver, ClientMutationID: "m1", Text: "x"}},
		"posing sender":  {Message: &appwire.SessionMessageRequest{Ref: controller.receiver, ClientMutationID: "m2", Text: "x", From: from("beta:session")}},
	} {
		if _, err := peer.Invoke(ctx, request); err == nil {
			t.Errorf("%s: accepted from a connected hub", name)
		}
	}
	if _, err := peer.Watch(ctx, appwire.SessionWatchRequest{Ref: controller.receiver}); err == nil {
		t.Error("a connected hub watched a session")
	}
	if len(controller.delivered) != 0 {
		t.Fatalf("delivered %+v", controller.delivered)
	}
	// A session cannot name a sender: that field is for hubs.
	if _, err := controller.send(t, appwire.SessionMessageRequest{Ref: controller.receiver, ClientMutationID: "m3", Text: "x", From: from("local:other")}); err == nil || len(controller.delivered) != 0 {
		t.Fatalf("a session chose its sender: %v, %+v", err, controller.delivered)
	}
	if _, err := peer.Invoke(ctx, appwire.SessionOperationRequest{Message: &appwire.SessionMessageRequest{Ref: controller.receiver, ClientMutationID: "m4", Text: "x", From: from("local:session")}}); err != nil {
		t.Fatal(err)
	}
	if want := (agent.PeerMessage{ID: "m4", FromRef: "alpha:session", FromName: "x", Text: "x"}); len(controller.delivered) != 1 || controller.delivered[0].FromRef != want.FromRef || controller.delivered[0].ID != want.ID {
		t.Fatalf("delivered %+v, want %+v", controller.delivered, want)
	}
}

// Listing reads git and a message can resume a session, so neither holds the
// requests behind it on the bridge both hubs share.
func TestSlowPeerRequestDoesNotHoldTheBridge(t *testing.T) {
	t.Parallel()
	server := appserver.NewServer(appserver.ServerConfig{ConcurrentRequest: concurrentForwardedRequest})
	entered, release := make(chan struct{}), make(chan struct{})
	appserver.HandleTyped(server.Router(), appwire.MethodHubSessionToolsPeer, func(context.Context, appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
		close(entered)
		<-release
		return appwire.SessionOperationResponse{}, nil
	})
	appserver.HandleTyped(server.Router(), appwire.MethodThreadModelSet, func(context.Context, appwire.ThreadModelSetParams) (appwire.EmptyResponse, error) {
		return appwire.EmptyResponse{}, nil
	})
	upstream := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
	defer upstream.Close()
	client := dialHubRPC(t, upstream)
	defer client.Close()
	mustInitializeHubClient(t, client)

	slow := make(chan error, 1)
	go func() {
		var out appwire.SessionOperationResponse
		slow <- client.Request(t.Context(), appwire.MethodHubSessionToolsPeer, appwire.SessionOperationRequest{Peers: &appwire.SessionPeersRequest{Source: "alpha"}}, &out)
	}()
	<-entered
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := client.ThreadModelSet(ctx, appwire.ThreadModelSetParams{Ref: "local:session", ModelProvider: "p", Model: "m"})
	close(release)
	if err != nil {
		t.Errorf("a request behind a slow peer request: %v", err)
	}
	if err := <-slow; err != nil {
		t.Error(err)
	}
}

// A host entry can point back at the hub that holds it.
func TestAHubIsNotItsOwnPeer(t *testing.T) {
	t.Parallel()
	hub := newMessageHub(t)
	connectHubs(t, hub.owner, "self-id", hub.owner, "self")
	if refs, _ := listedRefs(t, hub.owner, "local:caller", appwire.SessionPeersRequest{}); !slices.Equal(refs, []string{hub.receiver}) {
		t.Errorf("listed %v, want %s alone", refs, hub.receiver)
	}
	for _, source := range []string{"self", "self-id"} {
		ref := source + strings.TrimPrefix(hub.receiver, "local")
		if _, err := hub.send(t, appwire.SessionMessageRequest{Ref: ref, ClientMutationID: "m-" + source, Text: "x"}); err == nil {
			t.Errorf("a message to %s reached this hub", ref)
		}
	}
}

// connectBothWays makes each hub a host of the other.
func connectBothWays(t *testing.T) (left, right *messageHub) {
	t.Helper()
	left, right = newMessageHub(t), newMessageHub(t)
	connectHubs(t, left.owner, "left-id", right.owner, "right")
	connectHubs(t, right.owner, "right-id", left.owner, "left")
	return left, right
}

// detachHost drops a hub's own bridge to one of its hosts.
func detachHost(hub *sessionOperations, name string) {
	for _, source := range hub.sources.All() {
		if remote, ok := source.(*appsource.RemoteHubSource); ok && remote.ID() == name {
			remote.SetHostClientIfAttached(func(string) (*appwire.Client, bool) { return nil, false })
		}
	}
}

func TestHubsThatHostEachOtherListSessionsOnce(t *testing.T) {
	t.Parallel()
	left, right := connectBothWays(t)
	lists := func(hub, other *messageHub, name string, unreachable ...string) {
		t.Helper()
		refs, page := listedRefs(t, hub.owner, "local:caller", appwire.SessionPeersRequest{})
		slices.Sort(refs)
		want := []string{hub.receiver, name + ":caller", name + strings.TrimPrefix(other.receiver, "local")}
		slices.Sort(want)
		if !slices.Equal(refs, want) || !slices.Equal(page.Unreachable, unreachable) {
			t.Errorf("listed %v, unreachable %v, want %v, %v", refs, page.Unreachable, want, unreachable)
		}
	}
	lists(left, right, "right")
	lists(right, left, "left")

	// The other hub's bridge still reaches it.
	detachHost(left.owner, "right")
	lists(left, right, "right-id", "right")
}

// The sender goes by its host name whichever bridge carries the message, and a
// ref under the hub ID keeps working.
func TestHubsThatHostEachOtherNameASenderOneWay(t *testing.T) {
	t.Parallel()
	left, right := connectBothWays(t)
	thread := strings.TrimPrefix(right.receiver, "local")
	send := func(id, ref string) {
		t.Helper()
		if _, err := left.send(t, appwire.SessionMessageRequest{Ref: ref, ClientMutationID: id, Text: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	send("own-bridge", "right"+thread)
	send("hub-id", "right-id"+thread)
	detachHost(left.owner, "right")
	send("their-bridge", "right-id"+thread)
	if len(right.delivered) != 3 {
		t.Fatalf("delivered %+v", right.delivered)
	}
	for _, got := range right.delivered {
		if got.FromRef != "left:caller" {
			t.Errorf("message %s is from %s", got.ID, got.FromRef)
		}
	}
}

// A hub reports its own ID, so a host that reports another host's ID or name
// neither speaks for that host nor receives its messages.
func TestAHostCannotTakeAnotherHostsPlace(t *testing.T) {
	t.Parallel()
	for _, claim := range []string{"beta-id", "beta"} {
		for _, name := range []string{"alpha", "zeta"} {
			t.Run(name+" claims "+claim, func(t *testing.T) {
				t.Parallel()
				controller, beta, claimant := newMessageHub(t), newMessageHub(t), newMessageHub(t)
				connectHubs(t, controller.owner, "controller-id", beta.owner, "beta")
				connectHubReporting(t, controller.owner, "controller-id", claimant.owner, name, claim)

				if _, err := controller.send(t, appwire.SessionMessageRequest{Ref: "beta" + strings.TrimPrefix(beta.receiver, "local"), ClientMutationID: "to-beta", Text: "x"}); err != nil {
					t.Error(err)
				}
				if len(beta.delivered) != 1 || len(claimant.delivered) != 0 {
					t.Errorf("beta got %+v, %s got %+v", beta.delivered, name, claimant.delivered)
				}
				if _, err := claimant.send(t, appwire.SessionMessageRequest{Ref: "controller-id" + strings.TrimPrefix(controller.receiver, "local"), ClientMutationID: "from-claimant", Text: "x"}); err != nil {
					t.Fatal(err)
				}
				if len(controller.delivered) != 1 || controller.delivered[0].FromRef != name+":caller" {
					t.Errorf("delivered %+v", controller.delivered)
				}
			})
		}
	}
}

// Copied state gives two machines one hub ID, so the ID says nothing about
// which of them a bridge came from.
func TestAHubIDTwoHostsReportNamesNeither(t *testing.T) {
	t.Parallel()
	hub, other, copied := newMessageHub(t), newMessageHub(t), newMessageHub(t)
	connectHubReporting(t, hub.owner, "hub-id", copied.owner, "alpha", "other-id")
	connectHubReporting(t, hub.owner, "hub-id", other.owner, "beta", "other-id")
	if _, err := hub.send(t, appwire.SessionMessageRequest{Ref: "other-id" + strings.TrimPrefix(copied.receiver, "local"), ClientMutationID: "to-id", Text: "x"}); err == nil {
		t.Error("a ref to an ambiguous ID was accepted")
	}
	if len(copied.delivered)+len(other.delivered) != 0 {
		t.Errorf("a ref to an ambiguous ID reached alpha %+v, beta %+v", copied.delivered, other.delivered)
	}

	connectHubReporting(t, other.owner, "other-id", hub.owner, "hub", "hub-id")

	refs, _ := listedRefs(t, hub.owner, "local:caller", appwire.SessionPeersRequest{})
	if !slices.Contains(refs, "other-id:caller") {
		t.Errorf("the attached hub is missing from %v", refs)
	}
	if _, err := other.send(t, appwire.SessionMessageRequest{Ref: "hub" + strings.TrimPrefix(hub.receiver, "local"), ClientMutationID: "from-other", Text: "x"}); err != nil {
		t.Fatal(err)
	}
	if len(hub.delivered) != 1 || hub.delivered[0].FromRef != "other-id:caller" {
		t.Errorf("delivered %+v", hub.delivered)
	}
}
