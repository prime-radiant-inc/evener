package hub

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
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

type controllerBridge struct {
	client  appwire.SessionHubClient
	peerKey string
}

// controllerHubs holds the hubs that attached to this one, by hub ID. A
// controller has one client per live bridge, the newest last.
type controllerHubs struct {
	mu      sync.Mutex
	clients map[string][]controllerBridge
}

// add keeps client until its connection ends. Adding it again updates its
// verified peerKey when proven; a conflicting key from another hub is refused.
func (c *controllerHubs) add(lifetime context.Context, id string, client appwire.SessionHubClient, peerKeys ...string) error {
	peerKey := ""
	if len(peerKeys) > 0 {
		peerKey = peerKeys[0]
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.clients == nil {
		c.clients = map[string][]controllerBridge{}
	}
	for i := range c.clients[id] {
		existing := &c.clients[id][i]
		if existing.client == client {
			if peerKey != "" {
				existing.peerKey = peerKey
			}
			return nil
		}
		if existing.peerKey != peerKey {
			return appwire.Conflict("hub ID is already in use by another connected hub")
		}
	}
	c.clients[id] = append(c.clients[id], controllerBridge{client: client, peerKey: peerKey})
	context.AfterFunc(lifetime, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.clients[id] = slices.DeleteFunc(c.clients[id], func(live controllerBridge) bool { return live.client == client })
		if len(c.clients[id]) == 0 {
			delete(c.clients, id)
		}
	})
	return nil
}

// live returns the newest bridge of each attached controller.
func (c *controllerHubs) live() map[string]controllerBridge {
	c.mu.Lock()
	defer c.mu.Unlock()
	live := map[string]controllerBridge{}
	for id, bridges := range c.clients {
		live[id] = bridges[len(bridges)-1]
	}
	return live
}

func (o *sessionOperations) ensurePeerIdentity() (string, ed25519.PrivateKey) {
	o.peerIdentityOnce.Do(func() {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err == nil {
			o.peerPub = base64.RawURLEncoding.EncodeToString(pub)
			o.peerPriv = priv
		}
	})
	return o.peerPub, o.peerPriv
}

func (o *sessionOperations) peerPublicKey() string {
	pub, _ := o.ensurePeerIdentity()
	return pub
}

func peerProofMessage(challenge, verifierHubID, verifierKey, proverHubID, proverKey string) []byte {
	return []byte("evener-peer-identify-v1\x00" + challenge + "\x00" + verifierHubID + "\x00" + verifierKey + "\x00" + proverHubID + "\x00" + proverKey)
}

func (o *sessionOperations) signPeerChallenge(challenge, verifierHubID, verifierKey, selfHubID string) string {
	if challenge == "" {
		return ""
	}
	pub, priv := o.ensurePeerIdentity()
	if len(priv) == 0 {
		return ""
	}
	sig := ed25519.Sign(priv, peerProofMessage(challenge, verifierHubID, verifierKey, selfHubID, pub))
	return base64.RawURLEncoding.EncodeToString(sig)
}

func (o *sessionOperations) verifyPeerProof(challenge, selfHubID, selfKey, peerHubID, peerKey, proof string) bool {
	if challenge == "" || peerKey == "" || proof == "" {
		return false
	}
	pub, err := base64.RawURLEncoding.DecodeString(peerKey)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(proof)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(ed25519.PublicKey(pub), peerProofMessage(challenge, selfHubID, selfKey, peerHubID, peerKey), sig)
}

// peerHub is another hub one connection away. source is what its sessions are
// called here: a host's configured name, or a controller's hub ID.
type peerHub struct {
	source string
	// hubID is the hub's own durable ID as it reported it on this connection.
	// A delivery is keyed by that ID, never by source, so two names for one
	// hub key a delivery alike.
	hubID string
	// peerKey is the hub's verified instance public key, empty when this
	// connection proved none. An ID alone does not prove two routes reach one
	// hub, since copied hub state shares it.
	peerKey string
	invoke  func(context.Context, appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error)
}

func (o *sessionOperations) isSelfHost(remote *appsource.RemoteHubSource) bool {
	if o.hubID == "" || remote.PeerHubID() != o.hubID {
		return false
	}
	return remote.PeerHubKey() == o.peerPublicKey()
}

func (o *sessionOperations) isConfiguredHostName(name string) bool {
	if o.sources == nil {
		return false
	}
	for _, source := range o.sources.All() {
		if remote, ok := source.(*appsource.RemoteHubSource); ok && remote.ID() == name {
			return true
		}
	}
	return false
}

// hosts lists the configured hosts by name, without one that leads back here.
func (o *sessionOperations) hosts() []*appsource.RemoteHubSource {
	var hosts []*appsource.RemoteHubSource
	if o.sources == nil {
		return nil
	}
	for _, source := range o.sources.All() {
		if remote, ok := source.(*appsource.RemoteHubSource); ok && !o.isSelfHost(remote) {
			hosts = append(hosts, remote)
		}
	}
	return hosts
}

type verifiedAttachedHost struct {
	name    string
	peerKey string
}

// attachedHostIdentities maps each unambiguous hub ID reported by a single
// attached host to that host's configured name and verified instance key. Two
// hubs that host each other coalesce only when both directions prove the same
// instance key; an ID two hosts report names neither.
func (o *sessionOperations) attachedHostIdentities() map[string]verifiedAttachedHost {
	hosts, reports := map[string]verifiedAttachedHost{}, map[string]int{}
	for _, host := range o.hosts() {
		if id := host.PeerHubID(); id != "" {
			hosts[id] = verifiedAttachedHost{name: host.ID(), peerKey: host.PeerHubKey()}
			reports[id]++
		}
	}
	maps.DeleteFunc(hosts, func(id string, _ verifiedAttachedHost) bool { return reports[id] > 1 })
	return hosts
}

func (o *sessionOperations) coalescedHostName(peerID, controllerKey string) (string, bool) {
	if controllerKey == "" {
		return "", false
	}
	host, ok := o.attachedHostIdentities()[peerID]
	if !ok || host.peerKey == "" || host.peerKey != controllerKey {
		return "", false
	}
	return host.name, true
}

// peerHubs lists each configured host and each other connected hub, by source.
func (o *sessionOperations) peerHubs() []peerHub {
	var hubs []peerHub
	for _, host := range o.hosts() {
		hubs = append(hubs, peerHub{source: host.ID(), hubID: host.PeerHubID(), peerKey: host.PeerHubKey(), invoke: host.InvokePeer})
	}
	attached := o.attachedHostIdentities()
	for id, bridge := range o.controllers.live() {
		if host, ok := attached[id]; ok && bridge.peerKey != "" && host.peerKey == bridge.peerKey {
			continue
		}
		if o.isConfiguredHostName(id) {
			continue
		}
		hubs = append(hubs, peerHub{source: id, hubID: id, peerKey: bridge.peerKey, invoke: bridge.client.Invoke})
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
	if bridge, ok := o.controllers.live()[source]; ok && !o.isConfiguredHostName(source) {
		return peerHub{source: source, hubID: source, invoke: bridge.client.Invoke}, true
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
		if err := appserver.IdentifySessionToolsPeer(ctx, params.HubID, params.HubName); err != nil {
			return out, err
		}
		serverChallenge := appserver.SessionToolsPeerChallenge(ctx)
		verifiedKey := ""
		if params.PeerKey != "" && params.Proof != "" {
			if !o.verifyPeerProof(serverChallenge, o.hubID, o.peerPublicKey(), params.HubID, params.PeerKey, params.Proof) {
				return out, appwire.InvalidRequest("invalid peer identity proof")
			}
			verifiedKey = params.PeerKey
			appserver.RecordSessionToolsPeerKey(ctx, verifiedKey)
		}
		plainIdentify := params.PeerKey == "" && params.Challenge == "" && params.Proof == ""
		if (plainIdentify || verifiedKey != "") && validPeerHubID(params.HubID) && params.HubID != o.hubID {
			if client, lifetime := appserver.SessionToolsPeerClient(ctx); client != nil {
				if err := o.controllers.add(lifetime, params.HubID, client, verifiedKey); err != nil {
					return out, err
				}
			}
		}
		if plainIdentify {
			return appwire.SessionToolsPeerResponse{HubID: o.hubID}, nil
		}
		return appwire.SessionToolsPeerResponse{
			HubID:     o.hubID,
			PeerKey:   o.peerPublicKey(),
			Challenge: serverChallenge,
			Proof:     o.signPeerChallenge(params.Challenge, params.HubID, params.PeerKey, o.hubID),
		}, nil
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
		if name, ok := o.coalescedHostName(peer, appserver.SessionToolsPeerKey(ctx)); ok {
			source = name
		} else if o.isConfiguredHostName(peer) {
			return appwire.SessionOperationResponse{}, appwire.InvalidRequest("peer hub ID conflicts with a configured host name")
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

func (p hostHubPeer) PeerPublicKey() string {
	return p.operations.peerPublicKey()
}

func (p hostHubPeer) SignPeerChallenge(challenge, peerHubID, peerPublicKey, selfHubID string) string {
	return p.operations.signPeerChallenge(challenge, peerHubID, peerPublicKey, selfHubID)
}

func (p hostHubPeer) VerifyPeerProof(challenge, selfHubID, selfPublicKey, peerHubID, peerPublicKey, proof string) bool {
	return p.operations.verifyPeerProof(challenge, selfHubID, selfPublicKey, peerHubID, peerPublicKey, proof)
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
		page, err := o.localPeers(ctx, "", *request.Peers, o.listingRepositories(ctx), nil)
		if err != nil {
			return appwire.SessionOperationResponse{}, err
		}
		response.Peers = &page
	case request.Projects != nil:
		// The roster is answered to another hub on this hub's bridge alone.
		if hostRoutingOrigin(ctx) != hostRoutingOriginBridge {
			return response, appwire.InvalidRequest("a project roster is answered over an identified hub bridge")
		}
		if !validPeerHubID(request.Projects.Source) {
			return response, appwire.InvalidParams("a project roster between hubs names the hub it asks")
		}
		roster, err := o.projectRoster(ctx, *request.Projects)
		if err != nil {
			return appwire.SessionOperationResponse{}, err
		}
		response.Projects = &roster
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
		// The name the daemon shows beside the sender is this hub's own for the
		// hub that placed the request, never one the sending hub chose.
		fromHub := truncateNavigationRunes(o.sendingHubName(ctx, source), peerNameMaxRunes)
		receipt, err := o.deliverMessage(ctx, sender, fromHub, m)
		if err != nil {
			return appwire.SessionOperationResponse{}, err
		}
		response.Message = &receipt
	default:
		return appwire.SessionOperationResponse{}, appwire.InvalidRequest("a connected hub answers only session listings, messages and project rosters")
	}
	return response, nil
}

// sendingHubName is what the answering hub calls the hub that placed a bridged
// request: a configured host by its configured name, and a hub that dialed this
// one by the name it identified itself with.
func (o *sessionOperations) sendingHubName(ctx context.Context, source string) string {
	if o.isConfiguredHostName(source) {
		return source
	}
	return appserver.SessionToolsPeerName(ctx)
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

// messageAcross validates sender-side message bounds and rate limits before
// handing a message to the hub that runs its receiver. A project delivery
// whose answer is lost is sent once more with the same delivery ID.
func (o *sessionOperations) messageAcross(ctx context.Context, receiver appwire.Ref, sender appwire.SessionMessageSender, m appwire.SessionMessageRequest) (appwire.SessionMessageResponse, error) {
	var none appwire.SessionMessageResponse
	// A direct retry that carries no text asks for the message as it was first
	// sent to this receiver, which the receiving hub answers from its record
	// or receives once.
	if !m.ProjectDelivery && m.Text == "" {
		if recorded, ok := o.messageRates.envelope(sender.Ref, m.ClientMutationID); ok && recorded.Ref == m.Ref {
			m = recorded
		}
	}
	if err := o.validateSessionMessageContent(m); err != nil {
		return none, err
	}
	hub, ok := o.peerHubNamed(receiver.SourceID)
	if !ok {
		return none, appwire.Unavailable("no hub named " + receiver.SourceID + " is connected").NotAccepted(m.ClientMutationID)
	}
	// A direct message is charged here, before it leaves this hub. A project
	// delivery was charged once with its send.
	fresh := false
	if !m.ProjectDelivery {
		var err error
		if fresh, err = o.admitSenderMessageRate(sender.Ref, m.ClientMutationID); err != nil {
			return none, err
		}
		if fresh {
			o.messageRates.recordEnvelope(sender.Ref, m.ClientMutationID, m)
		}
	}
	m.Ref, m.From = appwire.Ref{SourceID: appwire.LocalSourceID, ThreadID: receiver.ThreadID}.String(), &sender
	send := func() (appwire.SessionMessageResponse, error) {
		response, err := hub.invoke(ctx, appwire.SessionOperationRequest{Message: &m})
		if wire, ok := errors.AsType[appwire.WireError](err); ok {
			switch {
			case wire.Code == appwire.CodeMethodNotFound:
				err = appwire.InvalidRequest("that host runs an older Evener and must be updated before its sessions can receive messages").NotAccepted(m.ClientMutationID)
			case wire.Code == appwire.CodeInvalidParams && m.ProjectDelivery:
				// The hub answered the roster but rejects the delivery's shape: it
				// predates project deliveries, and sending the same request again
				// can only be rejected the same way.
				err = appwire.InvalidRequest("that host's hub needs an update before its sessions can receive project messages").NotAccepted(m.ClientMutationID)
			}
		}
		if err != nil {
			return none, err
		}
		if response.Message == nil {
			return none, appwire.Unavailable("the hub returned no receipt")
		}
		return *response.Message, nil
	}
	response, err := send()
	// A lost answer leaves the delivery's outcome unknown. A project delivery
	// is sent once more under the same delivery ID: the receiving hub answers
	// one it recorded from that record, and nothing is delivered twice. A
	// refusal of that resend was refused before it reached the receiver and
	// says nothing about the first attempt, so the outcome stays unknown.
	if m.ProjectDelivery && err != nil && !refusedMessage(err) && ctx.Err() == nil {
		lost := err
		if response, err = send(); refusedMessage(err) {
			err = lost
		}
	}
	if err != nil {
		o.releaseRefusedMessageRate(sender.Ref, m.ClientMutationID, fresh, err)
		return none, err
	}
	return response, nil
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
