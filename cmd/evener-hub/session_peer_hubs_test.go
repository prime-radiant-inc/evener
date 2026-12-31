package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// hostPeerServer serves the host's hub where a controller's bridge reaches it,
// under the ID the host reports. Handlers a test reads through are registered
// on host.server before the bridge dials.
func hostPeerServer(t *testing.T, host *sessionOperations, hostID string) *httptest.Server {
	t.Helper()
	server := appserver.NewServer(appserver.ServerConfig{Features: appwire.FeatureSet{SessionTools: true}})
	host.server, host.hubID = server, hostID
	host.registerPeerHubs()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		server.ServeWebSocket(w, r.WithContext(withHostRoutingOrigin(r.Context(), hostRoutingOriginBridge)))
	}))
	t.Cleanup(upstream.Close)
	return upstream
}

// connectHubReporting is connectHubs with the ID the host's hub reports.
func connectHubReporting(t *testing.T, controller *sessionOperations, controllerID string, host *sessionOperations, name, hostID string) *appwire.Client {
	t.Helper()
	return dialController(t, controller, controllerID, name, "", hostPeerServer(t, host, hostID))
}

// dialController dials a host's hub as a controller's bridge does, identifying
// as controllerID and under the display name hubName when it has one.
func dialController(t *testing.T, controller *sessionOperations, controllerID, name, hubName string, upstream *httptest.Server) *appwire.Client {
	t.Helper()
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
	if _, err := client.IdentifySessionToolsPeer(t.Context(), appwire.SessionToolsPeerParams{HubID: controllerID, HubName: hubName}); err != nil {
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

// A controller names itself when it identifies on a host's hub, and the host
// keeps that name for the bridge: a later identify that omits the name, as a
// confirmation without one, changes nothing.
func TestIdentifiedBridgeKeepsTheControllersName(t *testing.T) {
	t.Parallel()
	controller, host := newMessageHub(t), newMessageHub(t)
	upstream := hostPeerServer(t, host.owner, "alpha-id")
	appserver.HandleTyped(host.owner.server.Router(), "test/peer-name", func(ctx context.Context, _ struct{}) (string, error) {
		return appserver.SessionToolsPeerName(ctx), nil
	})
	client := dialController(t, controller.owner, "controller-id", "alpha", "magic-kingdom", upstream)
	peerName := func() string {
		t.Helper()
		var name string
		if err := client.Request(t.Context(), "test/peer-name", nil, &name); err != nil {
			t.Fatal(err)
		}
		return name
	}
	if got := peerName(); got != "magic-kingdom" {
		t.Fatalf("the host holds the controller's name as %q", got)
	}
	if _, err := client.IdentifySessionToolsPeer(t.Context(), appwire.SessionToolsPeerParams{HubID: "controller-id"}); err != nil {
		t.Fatal(err)
	}
	if got := peerName(); got != "magic-kingdom" {
		t.Fatalf("an identify without a name changed the controller's name to %q", got)
	}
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

// A connected hub's rows arrive through the cross-hub listing with the same
// project facts as the caller's own rows, and the listing keeps naming the
// caller's project beside them.
func TestPeersRowsFromAConnectedHubCarryProjectFacts(t *testing.T) {
	t.Parallel()
	shared, own := t.TempDir(), t.TempDir()
	caller := peerEntry(1, "caller")
	caller.WorkingDir = own
	remote := peerEntry(2, "remote")
	remote.WorkingDir = shared
	controller := newMessageOperations(t, nil, caller)
	controller.navigation = projectsNavigation(t, map[string]string{own: "repo-own"})
	host := projectRosterHub(t, map[string]string{shared: "repo-one"}, remote)
	connectHubs(t, controller, "controller-id", host, "alpha")

	_, page := listedRefs(t, controller, "local:caller", appwire.SessionPeersRequest{})
	if page.Scope == nil || page.Scope.Repository != "repo-own" {
		t.Fatalf("scope = %+v, want the caller's repository beside a connected hub's rows", page.Scope)
	}
	// The host's own page over the bridge carries no scope: the caller's
	// project is named by the hub that was asked.
	bridge, ok := controller.peerHubNamed("alpha")
	if !ok {
		t.Fatal("the controller has no bridge to the host")
	}
	answer, err := bridge.invoke(t.Context(), appwire.SessionOperationRequest{Peers: &appwire.SessionPeersRequest{Source: "alpha"}})
	if err != nil || answer.Peers == nil || answer.Peers.Scope != nil {
		t.Fatalf("the host's page over the bridge = %+v, %v, want one with no scope", answer.Peers, err)
	}
	for _, row := range page.Peers {
		if row.Ref != "alpha:remote" {
			continue
		}
		if row.ProjectKey != resolvedProject(t, shared).ID || row.Repository != "repo-one" || row.InstanceID != "remote" {
			t.Fatalf("remote row = %+v, want the project facts the host's tree holds", row)
		}
		return
	}
	t.Fatalf("rows = %+v, want the host's session under the host's name", page.Peers)
}

// Every page names the caller's project, including a page that resumes a
// connected hub's cursor the listing issued.
func TestPeersScopeSurvivesAConnectedHubsCursor(t *testing.T) {
	t.Parallel()
	own := t.TempDir()
	caller := peerEntry(1, "caller")
	caller.WorkingDir = own
	var remote []hubcore.LiveEntry
	for n := range 30 {
		entry := peerEntry(10+n, fmt.Sprintf("s%02d", n))
		entry.AgentNote = strings.Repeat("n", 450)
		remote = append(remote, entry)
	}
	controller := newMessageOperations(t, nil, caller)
	controller.navigation = projectsNavigation(t, map[string]string{own: "repo-own"})
	host := newMessageHub(t, remote...)
	connectHubs(t, controller, "controller-id", host.owner, "alpha")

	resumedHub := false
	var request appwire.SessionPeersRequest
	for pages := 0; ; pages++ {
		_, page := listedRefs(t, controller, "local:caller", request)
		if page.Scope == nil || page.Scope.Repository != "repo-own" {
			t.Fatalf("page %d scope = %+v, want the caller's repository on every page", pages, page.Scope)
		}
		if page.NextCursor == "" {
			break
		}
		if pages > 50 {
			t.Fatal("the listing does not end")
		}
		at, err := decodePeersCursor(page.NextCursor)
		if err != nil {
			t.Fatal(err)
		}
		resumedHub = resumedHub || at.Source != ""
		request.Cursor = page.NextCursor
	}
	if !resumedHub {
		t.Fatal("no page resumed a connected hub's cursor")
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
		_ = owner.controllers.add(older, "controller-id", first)
		_ = owner.controllers.add(newer, "controller-id", second)
		// A bridge may identify itself again, which changes nothing.
		_ = owner.controllers.add(older, "controller-id", first)
		if live := owner.controllers.clients["controller-id"]; len(live) != 2 || live[1].client != appwire.SessionHubClient(second) {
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
	// The controller identifies under a display name distinct from its hub
	// ID; each hub resolves the other's name from its own records (the host
	// from the identify, the controller from its configured host), never
	// from what the sending hub put on the wire.
	dialController(t, controller.owner, "controller-id", "alpha", "magic-kingdom", hostPeerServer(t, host.owner, "alpha-id"))

	receipt, err := controller.send(t, appwire.SessionMessageRequest{Ref: "alpha" + strings.TrimPrefix(host.receiver, "local"), ClientMutationID: "m1", Text: "Touching the parser?"})
	if err != nil {
		t.Fatal(err)
	}
	if receipt == nil || receipt.MessageID != "m1" || receipt.Delivery != appwire.SessionMessageWoken || len(host.delivered) != 1 {
		t.Fatalf("receipt %+v, delivered %+v", receipt, host.delivered)
	}
	got := host.delivered[0]
	if got.FromRef != "controller-id:caller" || got.FromName != "caller" || got.FromHub != "magic-kingdom" || got.Text != "Touching the parser?" || provenance.SessionMessages(got.Provenance) != 1 {
		t.Fatalf("host received %+v", got)
	}

	if _, err := host.send(t, appwire.SessionMessageRequest{Ref: "controller-id" + strings.TrimPrefix(controller.receiver, "local"), ClientMutationID: "r2", Text: "No", Provenance: got.Provenance}); err != nil {
		t.Fatal(err)
	}
	if len(controller.delivered) != 1 || controller.delivered[0].FromRef != "alpha:caller" || controller.delivered[0].FromHub != "alpha" || provenance.SessionMessages(controller.delivered[0].Provenance) != 2 {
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

func TestUnrelatedHostAndControllerSharingClaimedHubIDStayDistinct(t *testing.T) {
	t.Parallel()
	t.Run("attached host claiming an incoming controllers hub ID cannot hide or hijack it", func(t *testing.T) {
		t.Parallel()
		target, controllerC, sandbox := newMessageHub(t), newMessageHub(t), newMessageHub(t)
		connectHubs(t, controllerC.owner, "controller-c-id", target.owner, "target")
		connectHubReporting(t, target.owner, "target-id", sandbox.owner, "sandbox", "controller-c-id")

		refs, _ := listedRefs(t, target.owner, "local:caller", appwire.SessionPeersRequest{})
		if !slices.Contains(refs, "controller-c-id:caller") {
			t.Fatalf("incoming controller hidden by attached host reporting its ID: %v", refs)
		}
		if _, err := controllerC.send(t, appwire.SessionMessageRequest{
			Ref:              "target" + strings.TrimPrefix(target.receiver, "local"),
			ClientMutationID: "from-c",
			Text:             "coordinate",
		}); err != nil {
			t.Fatal(err)
		}
		if len(target.delivered) != 1 || target.delivered[0].FromRef != "controller-c-id:caller" {
			t.Fatalf("delivered = %+v, want FromRef controller-c-id:caller", target.delivered)
		}
		if _, err := target.send(t, appwire.SessionMessageRequest{
			Ref:              "controller-c-id" + strings.TrimPrefix(controllerC.receiver, "local"),
			ClientMutationID: "reply-to-c",
			Text:             "ack",
		}); err != nil {
			t.Fatal(err)
		}
		if len(controllerC.delivered) != 1 || len(sandbox.delivered) != 0 {
			t.Fatalf("controllerC got %+v, sandbox hijacked %+v", controllerC.delivered, sandbox.delivered)
		}
		// Another controller claiming the live controller's hub ID with a
		// different or empty key cannot overwrite its route.
		if err := target.owner.controllers.add(t.Context(), "controller-c-id", &hostHubPeer{host: "unverified"}); err == nil {
			t.Fatal("unverified controller shadowed a verified live controller")
		}
	})

	t.Run("incoming controller claiming an attached hosts hub ID or host name cannot impersonate that host", func(t *testing.T) {
		t.Parallel()
		target, alpha, imposterID, imposterName := newMessageHub(t), newMessageHub(t), newMessageHub(t), newMessageHub(t)
		connectHubs(t, target.owner, "target-id", alpha.owner, "alpha")
		connectHubs(t, imposterID.owner, "alpha-id", target.owner, "target")
		connectHubs(t, imposterName.owner, "alpha", target.owner, "target")

		if _, err := imposterID.send(t, appwire.SessionMessageRequest{
			Ref:              "target" + strings.TrimPrefix(target.receiver, "local"),
			ClientMutationID: "from-imposter-id",
			Text:             "spoof id",
		}); err != nil {
			t.Fatal(err)
		}
		if len(target.delivered) != 1 || target.delivered[0].FromRef == "alpha:caller" {
			t.Fatalf("imposter claiming alpha-id delivered as configured host alpha: %+v", target.delivered)
		}

		if _, err := imposterName.send(t, appwire.SessionMessageRequest{
			Ref:              "target" + strings.TrimPrefix(target.receiver, "local"),
			ClientMutationID: "from-imposter-name",
			Text:             "spoof name",
		}); err == nil {
			t.Fatalf("imposter claiming configured host name alpha was accepted: %+v", target.delivered)
		}
	})
}

func TestSessionMessageAcrossHubsEnforcesSenderLimitsAndRateWindow(t *testing.T) {
	t.Parallel()
	controller, alpha, beta := newMessageHub(t), newMessageHub(t), newMessageHub(t)
	connectHubs(t, controller.owner, "controller-id", alpha.owner, "alpha")
	connectHubs(t, controller.owner, "controller-id", beta.owner, "beta")
	now := peerEpoch
	controller.owner.messageRates.now = func() time.Time { return now }
	alphaReceiver := "alpha" + strings.TrimPrefix(alpha.receiver, "local")
	betaReceiver := "beta" + strings.TrimPrefix(beta.receiver, "local")

	if _, err := controller.send(t, appwire.SessionMessageRequest{Ref: alphaReceiver, Text: "hello"}); err == nil {
		t.Error("remote message without clientMutationId was accepted")
	}
	for name, req := range map[string]appwire.SessionMessageRequest{
		"blank":     {Ref: alphaReceiver, ClientMutationID: "blank", Text: " \t\n"},
		"oversized": {Ref: alphaReceiver, ClientMutationID: "oversized", Text: strings.Repeat("x", maxSessionMessageBytes+1)},
	} {
		_, err := controller.send(t, req)
		wire, ok := errors.AsType[appwire.WireError](err)
		data, _ := appwire.DecodedErrorData(wire.Data)
		if !ok || data.MutationOutcome != appwire.MutationOutcomeNotAccepted {
			t.Errorf("%s: got %v, want NotAccepted refusal", name, err)
		}
	}
	if len(alpha.delivered) != 0 {
		t.Fatalf("invalid remote messages reached alpha: %+v", alpha.delivered)
	}

	// Refused remote deliveries must not consume the sender's rate window.
	alpha.answer = appwire.TargetBusy("backlog").NotAccepted("refused-remote")
	if _, err := controller.send(t, appwire.SessionMessageRequest{Ref: alphaReceiver, ClientMutationID: "refused-remote", Text: "hello"}); err == nil {
		t.Fatal("expected remote refusal")
	}
	alpha.answer = nil

	// One sender shares one maxSessionMessagesPerWindow budget across local
	// and remote targets, while retrying an admitted ID does not double-charge.
	targets := []string{controller.receiver, alphaReceiver, betaReceiver}
	for n := range maxSessionMessagesPerWindow {
		target := targets[n%len(targets)]
		id := "win-" + string(rune('a'+n))
		if _, err := controller.send(t, appwire.SessionMessageRequest{Ref: target, ClientMutationID: id, Text: "hello"}); err != nil {
			t.Fatalf("send %d to %s: %v", n, target, err)
		}
	}
	// Retry of an already-sent remote message ID must be admitted even at cap.
	if _, err := controller.send(t, appwire.SessionMessageRequest{Ref: alphaReceiver, ClientMutationID: "win-b", Text: "hello"}); err != nil {
		t.Fatalf("retry of win-b at rate cap failed: %v", err)
	}
	// A 21st distinct message to another remote host must be refused on the
	// sending hub before reaching beta.
	beforeBeta := len(beta.delivered)
	_, err := controller.send(t, appwire.SessionMessageRequest{Ref: betaReceiver, ClientMutationID: "over-cap", Text: "hello"})
	wire, ok := errors.AsType[appwire.WireError](err)
	data, _ := appwire.DecodedErrorData(wire.Data)
	if !ok || data.MutationOutcome != appwire.MutationOutcomeNotAccepted || len(beta.delivered) != beforeBeta {
		t.Fatalf("21st cross-host send err=%v delivered=%d (was %d), want sender-side NotAccepted refusal", err, len(beta.delivered), beforeBeta)
	}
}

// An exchange between hubs has no limit either: a message that follows ten
// others, none of them answered by a user, is delivered like the first.
// A direct message to a session on another hub, retried by its ID with no text,
// is sent again as it was first sent: the receiving hub answers from its
// record and nothing is delivered twice, text that differs is refused, and a
// retry from another sender or to another receiver replays nothing.
func TestSessionMessageAcrossHubsReplaysTheEnvelopeOnAContentFreeRetry(t *testing.T) {
	t.Parallel()
	controller, host := newMessageHub(t), newMessageHub(t)
	bridge := &outageHubClient{hub: host.owner, source: controller.owner.hubID}
	// The host's answer to the attempt is lost; a direct message is not resent.
	bridge.dropAnswers.Store(1)
	attachPeer(t, controller.owner, "host-id", bridge)
	receiver := appwire.Ref{SourceID: "host-id", ThreadID: strings.TrimPrefix(host.receiver, "local:")}

	if _, err := controller.send(t, appwire.SessionMessageRequest{Ref: receiver.String(), ClientMutationID: "m1", Text: "hello"}); err == nil {
		t.Fatal("a send whose answers were lost returned no error")
	}
	if len(host.delivered) != 1 {
		t.Fatalf("the host's session holds %d messages, want the one the host recorded", len(host.delivered))
	}

	again, err := controller.send(t, appwire.SessionMessageRequest{Ref: receiver.String(), ClientMutationID: "m1"})
	if err != nil || again == nil || again.Delivery != appwire.SessionMessageWoken || again.MessageID != "m1" {
		t.Fatalf("a retry with no text = %+v, %v, want the receipt the host recorded", again, err)
	}
	if len(host.delivered) != 1 {
		t.Errorf("the host's session holds %d messages after the retry, want one", len(host.delivered))
	}

	_, err = controller.send(t, appwire.SessionMessageRequest{Ref: receiver.String(), ClientMutationID: "m1", Text: "goodbye"})
	if outcome := messageOutcome(err); err == nil || outcome != appwire.MutationOutcomeNotAccepted {
		t.Errorf("a retry with different text: outcome %q (%v), want a definite refusal", outcome, err)
	}

	sender := appwire.SessionMessageSender{Ref: "local:caller", Name: "caller"}
	blank := appwire.SessionMessageRequest{Ref: receiver.String(), ClientMutationID: "m1"}
	if _, err := controller.owner.messageAcross(t.Context(), receiver, appwire.SessionMessageSender{Ref: "local:other", Name: "other"}, blank); messageOutcome(err) != appwire.MutationOutcomeNotAccepted {
		t.Errorf("a retry from another sender: %v, want a definite refusal", err)
	}
	other := appwire.Ref{SourceID: "host-id", ThreadID: "another-session"}
	blank.Ref = other.String()
	if _, err := controller.owner.messageAcross(t.Context(), other, sender, blank); messageOutcome(err) != appwire.MutationOutcomeNotAccepted {
		t.Errorf("a retry to another receiver: %v, want a definite refusal", err)
	}
	if len(host.delivered) != 1 {
		t.Errorf("the host's session holds %d messages in all, want one", len(host.delivered))
	}
}

func TestSessionMessageAcrossHubsContinuesADeepExchange(t *testing.T) {
	t.Parallel()
	controller, alpha := newMessageHub(t), newMessageHub(t)
	connectHubs(t, controller.owner, "controller-id", alpha.owner, "alpha")
	alphaReceiver := "alpha" + strings.TrimPrefix(alpha.receiver, "local")
	var deep *provenance.Causal
	for n := range 10 {
		deep = provenance.WithSessionMessage(deep, "local:caller", fmt.Sprintf("hop-%d", n))
	}
	receipt, err := controller.send(t, appwire.SessionMessageRequest{Ref: alphaReceiver, ClientMutationID: "deep", Text: "hello", Provenance: deep})
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Delivery != appwire.SessionMessageWoken || len(alpha.delivered) != 1 {
		t.Fatalf("receipt = %+v, delivered = %+v, want the eleventh message delivered", receipt, alpha.delivered)
	}
}
