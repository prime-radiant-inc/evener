package hub

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/internal/appserver"
)

// peerHubListTimeout bounds how long one unresponsive hub delays a listing.
const peerHubListTimeout = 5 * time.Second

// controllerHubs holds the hubs that attached to this one, by hub ID. A
// controller has one client per live bridge, the newest last.
type controllerHubs struct {
	mu      sync.Mutex
	clients map[string][]appwire.SessionHubClient
}

// add keeps client until its connection ends. Adding it again changes nothing.
func (c *controllerHubs) add(lifetime context.Context, id string, client appwire.SessionHubClient) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.clients == nil {
		c.clients = map[string][]appwire.SessionHubClient{}
	}
	if slices.Contains(c.clients[id], client) {
		return
	}
	c.clients[id] = append(c.clients[id], client)
	context.AfterFunc(lifetime, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.clients[id] = slices.DeleteFunc(c.clients[id], func(live appwire.SessionHubClient) bool { return live == client })
		if len(c.clients[id]) == 0 {
			delete(c.clients, id)
		}
	})
}

// live returns the newest client of each attached controller.
func (c *controllerHubs) live() map[string]appwire.SessionHubClient {
	c.mu.Lock()
	defer c.mu.Unlock()
	live := map[string]appwire.SessionHubClient{}
	for id, clients := range c.clients {
		live[id] = clients[len(clients)-1]
	}
	return live
}

// peerHub is another hub one connection away. source is what its sessions are
// called here: a host's configured name, or a controller's hub ID.
type peerHub struct {
	source string
	invoke func(context.Context, appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error)
}

// hosts lists the configured hosts by name, without one that leads back here.
func (o *sessionOperations) hosts() []*appsource.RemoteHubSource {
	var hosts []*appsource.RemoteHubSource
	if o.sources == nil {
		return nil
	}
	for _, source := range o.sources.All() {
		if remote, ok := source.(*appsource.RemoteHubSource); ok && (o.hubID == "" || remote.PeerHubID() != o.hubID) {
			hosts = append(hosts, remote)
		}
	}
	return hosts
}

// attachedHostNames maps the hub ID each attached host reports to that host's
// name. Two hubs can each be a host of the other, and a controller that is also
// a host goes by its host name. An ID two hosts report names neither. The ID is
// the hub's own word, so it never renames or reroutes a host.
func (o *sessionOperations) attachedHostNames() map[string]string {
	names, reports := map[string]string{}, map[string]int{}
	for _, host := range o.hosts() {
		if id := host.PeerHubID(); id != "" {
			names[id] = host.ID()
			reports[id]++
		}
	}
	maps.DeleteFunc(names, func(id, _ string) bool { return reports[id] > 1 })
	return names
}

// peerHubs lists each configured host and each other connected hub, by source.
func (o *sessionOperations) peerHubs() []peerHub {
	var hubs []peerHub
	for _, host := range o.hosts() {
		hubs = append(hubs, peerHub{host.ID(), host.InvokePeer})
	}
	names := o.attachedHostNames()
	for id, client := range o.controllers.live() {
		if _, ok := names[id]; !ok {
			hubs = append(hubs, peerHub{id, client.Invoke})
		}
	}
	slices.SortFunc(hubs, func(a, b peerHub) int { return strings.Compare(a.source, b.source) })
	return hubs
}

// peerHubNamed finds the hub a ref's source names. A controller's hub ID still
// reaches it over its own bridge after it is listed by host name, because
// sessions keep old refs.
func (o *sessionOperations) peerHubNamed(source string) (peerHub, bool) {
	hubs := o.peerHubs()
	if i := slices.IndexFunc(hubs, func(h peerHub) bool { return h.source == source }); i >= 0 {
		return hubs[i], true
	}
	if client, ok := o.controllers.live()[source]; ok {
		return peerHub{source, client.Invoke}, true
	}
	return peerHub{}, false
}

// registerPeerHubs lets a controller identify itself on its bridge, then ask
// for this hub's sessions and be asked for its own.
func (o *sessionOperations) registerPeerHubs() {
	appserver.HandleTyped(o.server.Router(), appwire.MethodHubSessionToolsIdentify, func(ctx context.Context, params appwire.SessionToolsPeerParams) (appwire.SessionToolsPeerResponse, error) {
		var out appwire.SessionToolsPeerResponse
		if hostRoutingOrigin(ctx) != hostRoutingOriginBridge || o.hubID == "" {
			return out, appwire.InvalidRequest("authenticated hub bridge required for peer identity")
		}
		if err := appserver.IdentifySessionToolsPeer(ctx, params.HubID); err != nil {
			return out, err
		}
		if client, lifetime := appserver.SessionToolsPeerClient(ctx); client != nil && validPeerHubID(params.HubID) && params.HubID != o.hubID {
			o.controllers.add(lifetime, params.HubID, client)
		}
		return appwire.SessionToolsPeerResponse{HubID: o.hubID}, nil
	})
	appserver.HandleTyped(o.server.Router(), appwire.MethodHubSessionToolsPeer, func(ctx context.Context, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
		peer := appserver.SessionToolsPeerID(ctx)
		if hostRoutingOrigin(ctx) != hostRoutingOriginBridge || !validPeerHubID(peer) {
			return appwire.SessionOperationResponse{}, appwire.InvalidRequest("identified hub bridge required")
		}
		// A host entry can lead back here. This hub's sessions are already local.
		if peer == o.hubID {
			if request.Peers != nil {
				return appwire.SessionOperationResponse{Peers: &appwire.SessionPeersResponse{Peers: []appwire.SessionPeer{}}}, nil
			}
			return appwire.SessionOperationResponse{}, appwire.InvalidRequest("that host is this hub; use the session's local ref")
		}
		source := peer
		if name, ok := o.attachedHostNames()[peer]; ok {
			source = name
		}
		return o.answerHub(ctx, source, request)
	})
}

func validPeerHubID(id string) bool {
	return id != "" && id != appwire.LocalSourceID && appwire.ValidRefPart(id)
}

// hubPeer answers what the hub of a connected host asks over the bridge this
// hub opened to it.
func (o *sessionOperations) hubPeer(host string) appwire.SessionHubClient {
	return hostHubPeer{operations: o, host: host}
}

type hostHubPeer struct {
	operations *sessionOperations
	host       string
}

func (hostHubPeer) State(context.Context) (appwire.ManagerView, error) {
	return appwire.ManagerView{}, appwire.MethodNotFound(appwire.MethodRuntimeSessionState)
}

func (hostHubPeer) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	return nil, appwire.MethodNotFound(appwire.MethodRuntimeSessionWatch)
}

func (p hostHubPeer) Invoke(ctx context.Context, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	return p.operations.answerHub(withHostRoutingOrigin(ctx, hostRoutingOriginBridge), p.host, request)
}

// answerHub serves another hub's sessions. It covers this hub's own sessions
// only, so two hosts of one controller cannot reach each other, and source
// comes from the connection, so a hub speaks only for its own sessions.
func (o *sessionOperations) answerHub(ctx context.Context, source string, request appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	var response appwire.SessionOperationResponse
	if err := request.Validate(); err != nil {
		return response, err
	}
	response.Actor = appwire.SessionActor{Kind: "peer"}
	switch {
	case request.Peers != nil:
		if !validPeerHubID(request.Peers.Source) {
			return response, appwire.InvalidParams("a listing between hubs names the hub it asks")
		}
		page, err := o.localPeers(ctx, "", *request.Peers)
		if err != nil {
			return appwire.SessionOperationResponse{}, err
		}
		response.Peers = &page
	case request.Message != nil:
		m := *request.Message
		if m.From == nil {
			return appwire.SessionOperationResponse{}, appwire.InvalidParams("a message between hubs names its sender")
		}
		from, ok := requalifyRef(m.From.Ref, appwire.LocalSourceID, source)
		if !ok {
			return appwire.SessionOperationResponse{}, appwire.InvalidParams("a hub sends messages for its own sessions only")
		}
		sender := appwire.SessionMessageSender{
			Ref:     from,
			Name:    truncateNavigationRunes(m.From.Name, peerNameMaxRunes),
			Project: truncateNavigationRunes(m.From.Project, peerNameMaxRunes),
		}
		receipt, err := o.deliverMessage(ctx, sender, m)
		if err != nil {
			return appwire.SessionOperationResponse{}, err
		}
		response.Message = &receipt
	default:
		return appwire.SessionOperationResponse{}, appwire.InvalidRequest("a connected hub can only list sessions and message them")
	}
	return response, nil
}

// requalifyRef moves a ref from one source's namespace to another's.
func requalifyRef(raw, from, to string) (string, bool) {
	ref, err := appwire.ParseRef(raw)
	if err != nil || ref.SourceID != from {
		return "", false
	}
	ref.SourceID = to
	return ref.String(), true
}

// list asks a hub for one page of its sessions. Rows outside its own namespace
// are dropped, and a page over the limits is refused.
func (h peerHub) list(ctx context.Context, request appwire.SessionPeersRequest) (appwire.SessionPeersResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, peerHubListTimeout)
	defer cancel()
	response, err := h.invoke(ctx, appwire.SessionOperationRequest{Peers: &request})
	if err != nil {
		return appwire.SessionPeersResponse{}, err
	}
	if response.Peers == nil {
		return appwire.SessionPeersResponse{}, appwire.Unavailable("the hub returned no peer list")
	}
	page := appwire.SessionPeersResponse{NextCursor: response.Peers.NextCursor}
	for _, peer := range response.Peers.Peers {
		if ref, err := appwire.ParseRef(peer.Ref); err == nil && ref.SourceID == h.source {
			page.Peers = append(page.Peers, peer)
		}
	}
	if fits, err := peersPageFits(page); err != nil || !fits {
		return appwire.SessionPeersResponse{}, cmp.Or(err, error(appwire.Unavailable("the hub returned an oversized peer list")))
	}
	return page, nil
}

// messageAcross hands a message to the hub that runs its receiver, which
// decides whether to accept it.
func (o *sessionOperations) messageAcross(ctx context.Context, receiver appwire.Ref, sender appwire.SessionMessageSender, m appwire.SessionMessageRequest) (appwire.SessionMessageResponse, error) {
	var none appwire.SessionMessageResponse
	if !o.cfg.PeerMessaging {
		return none, errPeerMessagingOff.NotAccepted(m.ClientMutationID)
	}
	hub, ok := o.peerHubNamed(receiver.SourceID)
	if !ok {
		return none, appwire.Unavailable("no hub named " + receiver.SourceID + " is connected").NotAccepted(m.ClientMutationID)
	}
	m.Ref, m.From = appwire.Ref{SourceID: appwire.LocalSourceID, ThreadID: receiver.ThreadID}.String(), &sender
	response, err := hub.invoke(ctx, appwire.SessionOperationRequest{Message: &m})
	if wire, ok := errors.AsType[appwire.WireError](err); ok && wire.Code == appwire.CodeMethodNotFound {
		return none, appwire.InvalidRequest("that host runs an older Evener and must be updated before its sessions can receive messages").NotAccepted(m.ClientMutationID)
	}
	if err != nil {
		return none, err
	}
	if response.Message == nil {
		return none, appwire.Unavailable("the hub returned no receipt")
	}
	return *response.Message, nil
}

// peersCursor resumes a listing inside one hub's sessions. This hub's own come
// first, under an empty source, then each connected hub's by name.
type peersCursor struct {
	Source string `json:"source,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}

func (c peersCursor) encode() (string, error) {
	raw, err := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw), err
}

func decodePeersCursor(encoded string) (peersCursor, error) {
	var cursor peersCursor
	if encoded == "" {
		return cursor, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err == nil {
		err = json.Unmarshal(raw, &cursor)
	}
	if err != nil {
		return cursor, appwire.InvalidParams("invalid peers cursor")
	}
	return cursor, nil
}
