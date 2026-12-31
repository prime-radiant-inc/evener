package hub

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"

	"primeradiant.com/evener/agent/provenance"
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
	olderHubReason       = "that host runs an older Evener that cannot list its project's sessions"
	unlistedInstance     = "that host listed the session without the instance to deliver to"
)

// messageProject sends one session's text to the other running sessions of
// its project. Git names the project by a repository, and the send reaches
// that repository's sessions on this hub and on every connected hub. With no
// repository the project is the caller's directory on this hub alone, and no
// other hub is asked. The send is charged once, here, before any receiver is
// listed, and a send refused outright leaves the sender's window; no delivery
// resumes a session.
//
// m.ClientMutationID names the send. A message ID the hub holds a record of is
// a retry: it is answered from that record, with the recorded text when the
// request carries none. Receivers recorded as delivered or refused receive
// nothing again; each delivery recorded as unknown or never attempted is
// attempted again, and each hub recorded unreachable is asked again. An ID
// with no record is a first attempt, which needs its text: the hub has
// nothing to replay and cannot say how an earlier attempt of that ID ended.
// The records live in memory, so a hub restart makes every retry a first
// attempt.
func (o *sessionOperations) messageProject(ctx context.Context, caller appwire.ManagerView, m appwire.SessionMessageRequest) (appwire.SessionMessageResponse, error) {
	var none appwire.SessionMessageResponse
	if err := o.validateSessionMessage(m); err != nil {
		return none, err
	}
	record, known := o.messageRates.projectSend(caller.Ref, m.ClientMutationID)
	switch {
	case known && m.Text != "" && m.Text != record.Text:
		return none, appwire.InvalidRequest("a message with that ID was sent with different text; retry it with no text to send the original again, or send the new text under a new message ID").NotAccepted(m.ClientMutationID)
	case !known && strings.TrimSpace(m.Text) == "":
		return none, appwire.InvalidRequest("no message with that ID is recorded here, so an earlier attempt of it may have been delivered and its outcome is unresolved; a fresh attempt needs the original text").NotAccepted(m.ClientMutationID)
	case !known:
		if err := o.validateSessionMessageContent(m); err != nil {
			return none, err
		}
	}
	if known {
		// A retry sends the message as it was first sent, whichever turn asks
		// for it, so a daemon that holds the first delivery sees the same
		// payload under the same ID.
		m.Text, m.Provenance = record.Text, record.Provenance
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
	s := &projectSend{o: o, ctx: ctx, sender: o.messageSender(caller), message: m, known: known}
	if known {
		s.replay(record)
	} else {
		_, repositories, err := o.ownProjects(ctx)
		if err != nil {
			return refused(err)
		}
		scope := o.callerScope(caller.Ref, repositories)
		if scope == nil {
			return refused(appwire.InvalidRequest("a session with neither a directory nor a repository has no project to message").NotAccepted(m.ClientMutationID))
		}
		s.scope = *scope
		// Each hub is asked and delivered to on its own, so one hub's deliveries
		// go one after another within its bridge's in-flight capacity while the
		// hubs go together.
		var waiting sync.WaitGroup
		for _, hub := range s.askedHubs() {
			waiting.Go(func() { s.toHub(hub) })
		}
		s.local(repositories)
		waiting.Wait()
	}
	settled := s.settled()
	response, err := settled.receipt(m.ClientMutationID, known)
	if err != nil {
		return refused(err)
	}
	o.messageRates.recordProjectSend(caller.Ref, m.ClientMutationID, settled)
	return response, nil
}

// projectSendRecord is what the hub keeps for one project send under the
// caller's message ID: the envelope it sent, and how each delivery ended.
// Deliveries recorded as delivered or refused are answered as they were;
// each one recorded as unknown or untried is attempted again, and each hub
// recorded unreachable is asked again.
type projectSendRecord struct {
	Text       string
	Provenance *provenance.Causal
	Scope      appwire.SessionCallerScope

	Delivered    []appwire.SessionProjectDelivered
	NotDelivered []appwire.SessionProjectNotDelivered
	// Untried lists the receivers the send ran out of time before trying.
	// A receipt reports each as not delivered with that reason; a retry
	// attempts the delivery.
	Untried     []projectDelivery
	Unknown     []projectDelivery
	Unreachable []appwire.SessionProjectUnreachable
}

// projectDelivery is one delivery of a project send that ended unknown, kept
// so a retry can attempt it again against the instance it was meant for.
type projectDelivery struct {
	// ref is the receiver as the sender spells it, and ownRef as its own hub
	// does; the delivery ID derives from ownRef and that hub's ID.
	ref, ownRef string
	hubID       string
	instance    string
}

// projectSend is one project message on its way to the receivers in scope.
// Its lists are written from one goroutine per hub, so they take the mutex.
type projectSend struct {
	o      *sessionOperations
	ctx    context.Context
	sender appwire.SessionMessageSender
	// message is the send: its text, lineage and message ID. A retry's text
	// and lineage are the recorded ones.
	message appwire.SessionMessageRequest
	// known says this send was answered from the hub's record.
	known bool
	scope appwire.SessionCallerScope

	mu           sync.Mutex
	delivered    []appwire.SessionProjectDelivered
	notDelivered []appwire.SessionProjectNotDelivered
	untried      []projectDelivery
	unknown      []projectDelivery
	unreachable  []appwire.SessionProjectUnreachable
}

// askedHubs lists the connected hubs the send asks for receivers. Two routes
// are one hub only when both prove the same instance, a reported ID and a
// verified instance key, so two configured names that reach one hub ask it
// once. Copied hub state can give two hubs one ID, so routes with different
// or unverified keys are each asked. A hub that has not reported its ID is
// kept apart by name.
func (s *projectSend) askedHubs() []peerHub {
	if s.scope.Repository == "" {
		return nil
	}
	var hubs []peerHub
	seen := map[string]bool{}
	for _, hub := range s.o.peerHubs() {
		key := "source:" + hub.source
		if hub.hubID != "" && hub.peerKey != "" {
			key = "hub:" + hub.hubID + "\x00" + hub.peerKey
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
		s.deliver(projectDelivery{ref: ref, ownRef: ref, hubID: s.o.hubID, instance: peer.InstanceID}, false)
	}
}

// toHub reads one hub's roster and delivers to its sessions in scope. A hub
// that cannot be asked is named unreachable with the reason, and its sessions
// are not guessed at.
func (s *projectSend) toHub(hub peerHub) {
	roster, err := hub.roster(s.ctx)
	if err != nil {
		s.refuseHub(hub.source, unreachableReason(err))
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
		// A delivery names the instance the listing named, so a session listed
		// without one cannot be addressed: its daemon would refuse the delivery
		// as an unknown outcome.
		if row.InstanceID == "" {
			s.refuse(projectDelivery{ref: ref.String()}, unlistedInstance)
			continue
		}
		own := appwire.Ref{SourceID: appwire.LocalSourceID, ThreadID: ref.ThreadID}
		s.deliver(projectDelivery{ref: ref.String(), ownRef: own.String(), hubID: hub.hubID, instance: row.InstanceID}, false)
	}
}

// unreachableReason is why a hub that did not answer its roster is named
// unreachable. A hub of an older Evener rejects the roster request itself,
// and its own error text says only that a field or method is unknown.
func unreachableReason(err error) string {
	if wire, ok := errors.AsType[appwire.WireError](err); ok && (wire.Code == appwire.CodeInvalidParams || wire.Code == appwire.CodeMethodNotFound) {
		return olderHubReason
	}
	return err.Error()
}

// replay answers a retry from the hub's record of the send. A receiver
// recorded as delivered or refused receives nothing again. Each delivery
// recorded as unknown is attempted once more against the instance it was
// meant for: the receiving hub answers from its own record of that delivery
// ID, and its session keeps one copy of the message, so the repeat delivers
// nothing twice, and a refusal of the attempt leaves the delivery unknown.
// A receiver the first attempt ran out of time before trying
// is attempted now, and each hub recorded unreachable is asked again: no
// delivery ever went to a hub that did not answer its roster, so its
// sessions can receive the message only now. A host recorded unreachable that
// no connected hub reaches any more is not asked again and still has its
// sessions to receive, so the retry's record keeps naming it unreachable.
func (s *projectSend) replay(record projectSendRecord) {
	s.scope = record.Scope
	s.delivered, s.notDelivered = record.Delivered, record.NotDelivered
	connected := map[string]bool{}
	for _, hub := range s.o.peerHubs() {
		connected[hub.source] = true
	}
	unreached := map[string]bool{}
	for _, host := range record.Unreachable {
		unreached[host.Host] = true
	}
	var waiting sync.WaitGroup
	for _, hub := range s.askedHubs() {
		if !unreached[hub.source] {
			continue
		}
		waiting.Go(func() { s.toHub(hub) })
	}
	for _, host := range record.Unreachable {
		if !connected[host.Host] {
			s.refuseHub(host.Host, host.Reason)
		}
	}
	for _, d := range record.Unknown {
		// The first attempt may have delivered, so a refusal now settles nothing.
		s.deliver(d, true)
	}
	for _, d := range record.Untried {
		s.deliver(d, false)
	}
	waiting.Wait()
}

// deliver attempts one delivery to the session instance the listing named and
// records how it ended. The delivery ID derives from the receiver's ref as its
// own hub spells it and that hub's ID, so every hub along the way derives the
// same ID for one delivery. A delivery that could not be derived reached
// nothing, so it is a refusal and not an unknown outcome; one whose turn
// never came inside the send's budget also reached nothing, and a retry
// attempts it. Every delivery waits no longer than a roster page: a receiver
// that has not answered by then is recorded unknown under its delivery ID,
// which a retry attempts again, and the receivers after it are still tried.
// unsettled says an earlier attempt of this delivery ended unknown: the first
// attempt may have delivered, so a refusal of this one leaves the outcome
// unknown and only an acceptance settles it.
func (s *projectSend) deliver(d projectDelivery, unsettled bool) {
	var delivery appwire.SessionMessageDelivery
	reason, unknown, untried := "", false, false
	id, err := identifier.DeriveDeliveryID(s.message.ClientMutationID, d.ownRef, d.hubID)
	switch {
	case err != nil:
		reason = err.Error()
	case s.ctx.Err() != nil:
		untried = true
	default:
		var response appwire.SessionMessageResponse
		ctx, cancel := context.WithTimeout(s.ctx, peerHubListTimeout)
		response, err = s.send(ctx, d, appwire.SessionMessageRequest{
			Ref: d.ownRef, ClientMutationID: id, Text: s.message.Text, Provenance: s.message.Provenance,
			ProjectDelivery: true, InstanceID: d.instance,
		})
		cancel()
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
		s.unknown = append(s.unknown, d)
	case untried:
		s.untried = append(s.untried, d)
	case reason != "" && !unsettled:
		s.notDelivered = append(s.notDelivered, appwire.SessionProjectNotDelivered{Ref: d.ref, Reason: reason})
	case reason != "":
		s.unknown = append(s.unknown, d)
	default:
		s.delivered = append(s.delivered, appwire.SessionProjectDelivered{Ref: d.ref, Delivery: string(delivery)})
	}
}

// refuse records a receiver that received nothing, with the reason.
func (s *projectSend) refuse(d projectDelivery, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notDelivered = append(s.notDelivered, appwire.SessionProjectNotDelivered{Ref: d.ref, Reason: reason})
}

// send takes one delivery to its receiver under ctx: this hub delivers to its
// own session, and a session of another hub goes to that hub over the bridge.
func (s *projectSend) send(ctx context.Context, d projectDelivery, delivery appwire.SessionMessageRequest) (appwire.SessionMessageResponse, error) {
	ref, err := appwire.ParseRef(d.ref)
	if err == nil && ref.SourceID != appwire.LocalSourceID {
		return s.o.messageAcross(ctx, ref, s.sender, delivery)
	}
	return s.o.deliverMessage(ctx, s.sender, "", delivery)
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

// settled is the send's record once every delivery has been attempted.
func (s *projectSend) settled() projectSendRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return projectSendRecord{
		Text: s.message.Text, Provenance: s.message.Provenance, Scope: s.scope,
		Delivered: s.delivered, NotDelivered: s.notDelivered, Untried: s.untried, Unknown: s.unknown, Unreachable: s.unreachable,
	}
}

// notDelivered lists every receiver that received nothing: the ones refused,
// and the ones the send ran out of time before trying.
func (r projectSendRecord) notDelivered() []appwire.SessionProjectNotDelivered {
	refused := slices.Clone(r.NotDelivered)
	for _, d := range r.Untried {
		refused = append(refused, appwire.SessionProjectNotDelivered{Ref: d.ref, Reason: untriedReason})
	}
	return refused
}

// receipt assembles the send's receipt with its lists first and its summary
// last, so a result cut at the end still carries exact counts. A send that
// found no receiver is refused as empty only when every source in scope
// answered: a hub that could not be asked leaves the send accepted and that
// hub named, because an outage is never an empty project. known says the
// hub answered from its record of the message ID; a first attempt says it
// found none.
func (r projectSendRecord) receipt(messageID string, known bool) (appwire.SessionMessageResponse, error) {
	unknown := make([]string, len(r.Unknown))
	for i, d := range r.Unknown {
		unknown[i] = d.ref
	}
	notDelivered := r.notDelivered()
	receipt := appwire.SessionProjectReceipt{
		Delivered: r.Delivered, NotDelivered: notDelivered, Unknown: unknown, Unreachable: r.Unreachable,
		Counts: appwire.SessionProjectCounts{
			Delivered: len(r.Delivered), NotDelivered: len(notDelivered), Unknown: len(unknown), Unreachable: len(r.Unreachable),
		},
		Scope: r.Scope, MessageID: messageID, KnownRecord: known,
	}
	if receipt.Counts.Delivered+receipt.Counts.NotDelivered+receipt.Counts.Unknown+receipt.Counts.Unreachable == 0 {
		empty := "no other session of this repository is running"
		if r.Scope.Repository == "" {
			empty = "no other session in this directory is running"
		}
		return appwire.SessionMessageResponse{}, appwire.InvalidRequest(empty).NotAccepted(messageID)
	}
	byRef := strings.Compare
	slices.SortFunc(receipt.Delivered, func(a, b appwire.SessionProjectDelivered) int { return byRef(a.Ref, b.Ref) })
	slices.SortFunc(receipt.NotDelivered, func(a, b appwire.SessionProjectNotDelivered) int { return byRef(a.Ref, b.Ref) })
	slices.Sort(receipt.Unknown)
	slices.SortFunc(receipt.Unreachable, func(a, b appwire.SessionProjectUnreachable) int { return byRef(a.Host, b.Host) })
	return appwire.SessionMessageResponse{Project: &receipt}, nil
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
