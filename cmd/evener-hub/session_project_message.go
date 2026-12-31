package hub

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
)

const (
	// The daemon refuses a delivery meant for an instance a Clear replaced
	// since the listing. That refusal carries no typed code, so its message
	// is what recognizes it.
	staleInstanceRefusal = "thread instance is stale"
	clearedReason        = "that session was cleared after it was listed"
	untriedReason        = "the send ran out of time before this session was tried"
	unknownHubReason     = "that hub has not reported its ID"
)

// messageProject sends one session's text to the other running sessions of
// its project. Git names the project by a repository, and the send reaches
// that repository's sessions on this hub and on every connected hub. With no
// repository the project is the caller's directory on this hub alone, and no
// other hub is asked. The send is charged once, here, before any receiver is
// listed, and a send refused outright leaves the sender's window; no delivery
// resumes a session.
func (o *sessionOperations) messageProject(ctx context.Context, caller appwire.ManagerView, m appwire.SessionMessageRequest) (appwire.SessionMessageResponse, error) {
	var none appwire.SessionMessageResponse
	if err := o.validateSessionMessageContent(m); err != nil {
		return none, err
	}
	fresh, err := o.admitSenderMessageRate(caller.Ref, m.ClientMutationID)
	if err != nil {
		return none, err
	}
	// A refusal after the charge reached no receiver, so it does not use the
	// sender's window; an accepted send keeps its charge.
	refused := func(err error) (appwire.SessionMessageResponse, error) {
		if fresh {
			o.messageRates.release(caller.Ref, m.ClientMutationID)
		}
		return none, err
	}
	_, repositories, err := o.ownProjects(ctx)
	if err != nil {
		return refused(err)
	}
	scope := o.callerScope(caller.Ref, repositories)
	if scope == nil {
		return refused(appwire.InvalidRequest("a session with neither a directory nor a repository has no project to message").NotAccepted(m.ClientMutationID))
	}
	s := &projectSend{o: o, ctx: ctx, scope: *scope, message: m, sender: o.messageSender(caller)}
	// Each hub is asked and delivered to on its own, so one hub's deliveries
	// go one after another within its bridge's in-flight capacity while the
	// hubs go together.
	var waiting sync.WaitGroup
	for _, hub := range s.askedHubs() {
		waiting.Go(func() { s.toHub(hub) })
	}
	s.local(repositories)
	waiting.Wait()
	response, err := s.receipt(m.ClientMutationID)
	if err != nil {
		return refused(err)
	}
	return response, nil
}

// projectSend is one project message on its way to the receivers in scope.
// Its lists are written from one goroutine per hub, so they take the mutex.
type projectSend struct {
	o      *sessionOperations
	ctx    context.Context
	sender appwire.SessionMessageSender
	// message is the caller's send: its text, lineage and message ID.
	message appwire.SessionMessageRequest
	scope   appwire.SessionScope

	mu           sync.Mutex
	delivered    []appwire.SessionProjectDelivered
	notDelivered []appwire.SessionProjectNotDelivered
	unknown      []string
	unreachable  []appwire.SessionProjectUnreachable
}

// askedHubs lists the connected hubs the send asks for receivers, one per hub
// ID, so two configured names that reach one hub ask it once. A directory send
// asks none: its project is the caller's directory on this hub. A hub that
// has not reported its ID is kept apart by name.
func (s *projectSend) askedHubs() []peerHub {
	if s.scope.Repository == "" {
		return nil
	}
	var hubs []peerHub
	seen := map[string]bool{}
	for _, hub := range s.o.peerHubs() {
		key := hub.hubID
		if key == "" {
			key = "source:" + hub.source
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		hubs = append(hubs, hub)
	}
	return hubs
}

// inScope reports whether a session working in the project key, whose tree
// row recorded repository, belongs to the send's project.
func (s *projectSend) inScope(key, repository string) bool {
	if s.scope.Repository != "" {
		return repository == s.scope.Repository
	}
	return key == s.scope.Directory
}

// local delivers to this hub's running sessions in scope. The roster alone
// lists them, so an exited session is never addressed or resumed, and each
// delivery goes to the instance the listing named.
func (s *projectSend) local(repositories map[string]string) {
	for _, entry := range s.o.cfg.Roster.Listing() {
		ref := peerRef(entry)
		if entry.Crashed || ref == s.sender.Ref {
			continue
		}
		peer := s.o.peerFromEntry(ref, entry, repositories)
		if !s.inScope(peer.ProjectKey, peer.Repository) {
			continue
		}
		s.deliver(ref, ref, s.o.hubID, peer.InstanceID, func(delivery appwire.SessionMessageRequest) (appwire.SessionMessageResponse, error) {
			return s.o.deliverMessage(s.ctx, s.sender, delivery)
		})
	}
}

// toHub reads one hub's roster and delivers to its sessions in scope. A hub
// that cannot be asked is named unreachable with the reason, and its sessions
// are not guessed at.
func (s *projectSend) toHub(hub peerHub) {
	roster, err := hub.roster(s.ctx)
	if err != nil {
		s.refuseHub(hub.source, err.Error())
		return
	}
	// A delivery ID derives from the receiving hub's own ID, which a bridge
	// reports when it identifies; a hub that answered without one cannot have
	// its sessions addressed.
	if hub.hubID == "" {
		s.refuseHub(hub.source, unknownHubReason)
		return
	}
	for _, row := range roster.Sessions {
		ref, err := appwire.ParseRef(row.Ref)
		if err != nil || ref.SourceID != hub.source || !s.inScope(row.ProjectKey, row.Repository) {
			continue
		}
		own := appwire.Ref{SourceID: appwire.LocalSourceID, ThreadID: ref.ThreadID}
		s.deliver(ref.String(), own.String(), hub.hubID, row.InstanceID, func(delivery appwire.SessionMessageRequest) (appwire.SessionMessageResponse, error) {
			return s.o.messageAcross(s.ctx, ref, s.sender, delivery)
		})
	}
}

// deliver attempts one delivery to the session instance the listing named and
// records how it ended. The delivery ID is derived from the receiver's ref as
// its own hub spells it (ownRef) and that hub's ID, so every hub along the way
// derives the same ID for one delivery. ref is the receiver as the sender
// spells it. A delivery that could not be derived, or whose turn never came
// inside the send's budget, reached nothing, so it is a refusal and not an
// unknown outcome.
func (s *projectSend) deliver(ref, ownRef, hubID, instance string, attempt func(appwire.SessionMessageRequest) (appwire.SessionMessageResponse, error)) {
	var delivery appwire.SessionMessageDelivery
	reason, unknown := "", false
	id, err := identifier.DeriveDeliveryID(s.message.ClientMutationID, ownRef, hubID)
	switch {
	case err != nil:
		reason = err.Error()
	case s.ctx.Err() != nil:
		reason = untriedReason
	default:
		var response appwire.SessionMessageResponse
		response, err := attempt(appwire.SessionMessageRequest{
			Ref: ownRef, ClientMutationID: id, Text: s.message.Text, Provenance: s.message.Provenance,
			ProjectDelivery: true, InstanceID: instance,
		})
		switch {
		case err == nil:
			delivery = response.Delivery
		case refusedMessage(err):
			reason = projectRefusalReason(err)
		default:
			unknown = true
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case unknown:
		s.unknown = append(s.unknown, ref)
	case reason != "":
		s.notDelivered = append(s.notDelivered, appwire.SessionProjectNotDelivered{Ref: ref, Reason: reason})
	default:
		s.delivered = append(s.delivered, appwire.SessionProjectDelivered{Ref: ref, Delivery: string(delivery)})
	}
}

// projectRefusalReason is the receipt's reason for a receiver that refused
// its delivery. The receiving hub names an archived, crashed or exited
// receiver itself; a cleared one is recognized by the daemon's refusal.
func projectRefusalReason(err error) string {
	if wire, ok := errors.AsType[appwire.WireError](err); ok && wire.Message == staleInstanceRefusal {
		return clearedReason
	}
	return err.Error()
}

func (s *projectSend) refuseHub(host, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unreachable = append(s.unreachable, appwire.SessionProjectUnreachable{Host: host, Reason: reason})
}

// receipt assembles the send's receipt with its lists first and its summary
// last, so a result cut at the end still carries exact counts. A send that
// found no receiver is refused as empty only when every source in scope
// answered: a hub that could not be asked leaves the send accepted and that
// hub named, because an outage is never an empty project.
func (s *projectSend) receipt(messageID string) (appwire.SessionMessageResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := appwire.SessionProjectReceipt{
		Delivered: s.delivered, NotDelivered: s.notDelivered, Unknown: s.unknown, Unreachable: s.unreachable,
		Counts: appwire.SessionProjectCounts{
			Delivered: len(s.delivered), NotDelivered: len(s.notDelivered), Unknown: len(s.unknown), Unreachable: len(s.unreachable),
		},
		Scope: s.scope, MessageID: messageID,
	}
	if r.Counts.Delivered+r.Counts.NotDelivered+r.Counts.Unknown+r.Counts.Unreachable == 0 {
		empty := "no other session of this repository is running"
		if s.scope.Repository == "" {
			empty = "no other session in this directory is running"
		}
		return appwire.SessionMessageResponse{}, appwire.InvalidRequest(empty).NotAccepted(messageID)
	}
	byRef := strings.Compare
	slices.SortFunc(r.Delivered, func(a, b appwire.SessionProjectDelivered) int { return byRef(a.Ref, b.Ref) })
	slices.SortFunc(r.NotDelivered, func(a, b appwire.SessionProjectNotDelivered) int { return byRef(a.Ref, b.Ref) })
	slices.SortFunc(r.Unknown, byRef)
	slices.SortFunc(r.Unreachable, func(a, b appwire.SessionProjectUnreachable) int { return byRef(a.Host, b.Host) })
	return appwire.SessionMessageResponse{Project: &r}, nil
}

// roster asks a hub for all of its own projects and running sessions, from the
// first page to the end of its cursor. Rows arrive under the name this hub
// asks by.
func (h peerHub) roster(ctx context.Context) (appwire.ProjectRosterResponse, error) {
	var roster appwire.ProjectRosterResponse
	for cursor := ""; ; {
		// A page waits no longer than a listing page, so a hub that stops
		// answering delays the send by that long alone.
		pageCtx, cancel := context.WithTimeout(ctx, peerHubListTimeout)
		response, err := h.invoke(pageCtx, appwire.SessionOperationRequest{Projects: &appwire.ProjectRosterParams{Source: h.source, Cursor: cursor}})
		cancel()
		if err != nil {
			return roster, err
		}
		if response.Projects == nil {
			return roster, appwire.Unavailable("the hub returned no project roster")
		}
		roster.Projects = append(roster.Projects, response.Projects.Projects...)
		roster.Sessions = append(roster.Sessions, response.Projects.Sessions...)
		if response.Projects.NextCursor == "" {
			return roster, nil
		}
		cursor = response.Projects.NextCursor
	}
}
