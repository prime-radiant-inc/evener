package hub

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

const (
	maxSessionMessageBytes = 16 << 10
	// The rate limit is the only bound on how fast one sender messages others.
	maxSessionMessagesPerWindow = 20
	sessionMessageWindow        = 10 * time.Minute
)

// sessionMessageRates counts each sender's recent messages and keeps the
// record of every delivery this hub has answered. Both live in memory: a hub
// restart starts every sender afresh and forgets every record. A sweep
// forgets what the rate window has passed, so what is held stays bounded by
// the window.
type sessionMessageRates struct {
	mu   sync.Mutex
	sent map[string][]sentSessionMessage
	// deliveries holds one record per delivery ID. The ID alone names the
	// receiver and the hub that owns it, so it needs no sender beside it.
	deliveries map[string]deliveryRecord
	// sweptAt is when the last sweep ran; the next runs once the window has
	// passed, so recording a delivery does not walk every record.
	sweptAt time.Time
	now     func() time.Time
}

// sentSessionMessage is one message a sender has sent inside the window.
type sentSessionMessage struct {
	id string
	at time.Time
	// receiver is the session instance the message was first sent to, empty
	// until a delivery is attempted. A Clear gives the same ref a new instance,
	// which never saw the message ID.
	receiver string
	// project is the hub's record of the project send made under id, kept once
	// that send is answered. A direct message has none.
	project *projectSendRecord
	// envelope is the request a direct message to another hub was first sent
	// as, kept so a retry with no text sends the same message again.
	envelope *appwire.SessionMessageRequest
}

// deliveryRecord is what this hub holds for one delivery: who sent it, the
// session instance it was meant for, the message, and how it ended. A repeated
// delivery ID is answered from the record and delivers nothing again.
type deliveryRecord struct {
	ID       string
	Sender   string
	Receiver string
	Text     string
	Instance string
	Outcome  deliveryOutcome
	at       time.Time
}

// deliveryOutcome is how a delivery ended. An accepted one carries the
// delivery that tells when the receiver reads it, a refused one its reason,
// and an unknown one the failure that left it unsettled: the first attempt
// may have delivered, so a later refusal never replaces it.
type deliveryOutcome struct {
	Kind     string
	Delivery appwire.SessionMessageDelivery
	Reason   string
}

const (
	deliveryAccepted = "accepted"
	deliveryRefused  = "refused"
	deliveryUnknown  = "unknown"
)

func (r *sessionMessageRates) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// lookup returns the record of a delivery this hub answered, or none once the
// rate window has passed it.
func (r *sessionMessageRates) lookup(deliveryID string) (deliveryRecord, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.deliveries[deliveryID]
	if !ok {
		return deliveryRecord{}, false
	}
	if r.clock().Sub(rec.at) > sessionMessageWindow {
		delete(r.deliveries, deliveryID)
		return deliveryRecord{}, false
	}
	return rec, true
}

// sweepIfDue forgets what the window has passed once a window has gone by
// since the last sweep. Both a delivery recorded and a send admitted run
// it, so a hub whose sessions only send still forgets its expired senders.
func (r *sessionMessageRates) sweepIfDue(now time.Time) {
	if now.Sub(r.sweptAt) > sessionMessageWindow {
		r.sweep(now)
		r.sweptAt = now
	}
}

// record keeps how a delivery ended, and sweeps once a window.
func (r *sessionMessageRates) record(rec deliveryRecord) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.clock()
	r.sweepIfDue(now)
	if r.deliveries == nil {
		r.deliveries = map[string]deliveryRecord{}
	}
	rec.at = now
	r.deliveries[rec.ID] = rec
}

// sweep forgets the delivery records the window has passed, and the senders
// whose every message has passed with it: a sender that sends again drops its
// own old messages, so only one that never does needs the sweep.
func (r *sessionMessageRates) sweep(now time.Time) {
	maps.DeleteFunc(r.deliveries, func(_ string, known deliveryRecord) bool { return now.Sub(known.at) > sessionMessageWindow })
	maps.DeleteFunc(r.sent, func(_ string, messages []sentSessionMessage) bool {
		return !slices.ContainsFunc(messages, func(m sentSessionMessage) bool { return now.Sub(m.at) <= sessionMessageWindow })
	})
}

// admit records message id from sender, or reports that the sender has used up
// its window. A retry of a recorded message is always admitted, and is not
// fresh.
func (r *sessionMessageRates) admit(sender, id string) (fresh, admitted bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.clock()
	r.sweepIfDue(now)
	recent := slices.DeleteFunc(r.sent[sender], func(m sentSessionMessage) bool { return now.Sub(m.at) > sessionMessageWindow })
	known := slices.ContainsFunc(recent, func(m sentSessionMessage) bool { return m.id == id })
	fresh = !known && len(recent) < maxSessionMessagesPerWindow
	if fresh {
		recent = append(recent, sentSessionMessage{id: id, at: now})
	}
	if r.sent == nil {
		r.sent = map[string][]sentSessionMessage{}
	}
	r.sent[sender] = recent
	return fresh, known || fresh
}

// pin names the instance message id must reach: the one its first delivery
// went to, which is instance when this is the first.
func (r *sessionMessageRates) pin(sender, id, instance string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.sent[sender] {
		if m := &r.sent[sender][i]; m.id == id {
			m.receiver = cmp.Or(m.receiver, instance)
			return m.receiver
		}
	}
	return instance
}

// release forgets a message its receiver refused.
func (r *sessionMessageRates) release(sender, id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent[sender] = slices.DeleteFunc(r.sent[sender], func(m sentSessionMessage) bool { return m.id == id })
}

// projectSend returns the hub's record of the project send made under id, for
// as long as the sender's rate window holds the message.
func (r *sessionMessageRates) projectSend(sender, id string) (projectSendRecord, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.clock()
	for _, m := range r.sent[sender] {
		if m.id == id && now.Sub(m.at) <= sessionMessageWindow && m.project != nil {
			return *m.project, true
		}
	}
	return projectSendRecord{}, false
}

// recordProjectSend keeps the outcome of the project send made under id.
func (r *sessionMessageRates) recordProjectSend(sender, id string, record projectSendRecord) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.sent[sender] {
		if m := &r.sent[sender][i]; m.id == id {
			m.project = &record
			return
		}
	}
}

// recordEnvelope keeps the request a direct message was first sent as.
func (r *sessionMessageRates) recordEnvelope(sender, id string, request appwire.SessionMessageRequest) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.sent[sender] {
		if m := &r.sent[sender][i]; m.id == id && m.envelope == nil {
			kept := request
			m.envelope = &kept
			return
		}
	}
}

// envelope returns the request a direct message was first sent as, for as
// long as the sender's rate window holds the message.
func (r *sessionMessageRates) envelope(sender, id string) (appwire.SessionMessageRequest, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.clock()
	for _, m := range r.sent[sender] {
		if m.id == id && now.Sub(m.at) <= sessionMessageWindow && m.envelope != nil {
			return *m.envelope, true
		}
	}
	return appwire.SessionMessageRequest{}, false
}

// message sends one session's text to another, here or on a connected hub.
// Every fact about the sender comes from its authenticated binding and the
// roster.
func (o *sessionOperations) message(ctx context.Context, caller appwire.ManagerView, m appwire.SessionMessageRequest) (appwire.SessionMessageResponse, error) {
	var none appwire.SessionMessageResponse
	if _, err := sessionInputProof(ctx, caller.Ref); err != nil {
		return none, err
	}
	if m.From != nil {
		return none, appwire.InvalidParams("a session does not name its own sender")
	}
	// A project delivery's flag and instance are the hub's own, set between
	// hubs, and the flag lifts a delivery out of the sender's window.
	if m.ProjectDelivery || m.InstanceID != "" {
		return none, appwire.InvalidParams("a session's request carries no project delivery or instance; the hub sets both between hubs")
	}
	if m.ToProject {
		return o.messageProject(ctx, caller, m)
	}
	sender := o.messageSender(caller)
	if ref, err := appwire.ParseRef(m.Ref); err == nil && ref.SourceID != appwire.LocalSourceID {
		return o.messageAcross(ctx, ref, sender, m)
	}
	return o.deliverMessage(ctx, sender, "", m)
}

// messageSender is how a receiver's session knows the caller: its ref, and the
// name and project this hub's listing gives it.
func (o *sessionOperations) messageSender(caller appwire.ManagerView) appwire.SessionMessageSender {
	sender := appwire.SessionMessageSender{Ref: caller.Ref, Name: caller.Ref}
	if entry, ok := o.liveEntry(caller.Ref); ok {
		peer := o.peerFromEntry(caller.Ref, entry, treeIndex{})
		sender.Name, sender.Project = peer.Name, peer.Project
	}
	return sender
}

// deliverMessage hands a message to one of this hub's own sessions. A direct
// message resumes a receiver whose process has exited; a project delivery
// reaches a running session alone and goes to the instance its listing named.
// m.ClientMutationID is the delivery ID: one this hub has already answered
// is answered again from its record, before any admission check, when it is
// the same message from the same sender to the same receiver, or when it
// carries no text, which asks for the recorded message again; the same ID
// with other text is refused, since the receiver saw only the first. A
// delivery recorded as unknown may have been delivered, so it is attempted once
// more against the instance it was meant for: the daemon's own keyed replay
// answers one it already holds and takes one it never got.
func (o *sessionOperations) deliverMessage(ctx context.Context, sender appwire.SessionMessageSender, fromHub string, m appwire.SessionMessageRequest) (appwire.SessionMessageResponse, error) {
	var none appwire.SessionMessageResponse
	rec, recorded := o.messageRates.lookup(m.ClientMutationID)
	if recorded && rec.Sender == sender.Ref && rec.Receiver == m.Ref && m.Text == "" {
		// A retry that omits its text asks for the recorded message again.
		m.Text = rec.Text
	}
	if recorded && rec.Outcome.Kind != deliveryUnknown {
		if rec.Sender != sender.Ref || rec.Receiver != m.Ref || rec.Text != m.Text {
			return none, appwire.InvalidRequest("that clientMutationId was used for another message; a retry repeats its text, and new text needs a new clientMutationId").NotAccepted(m.ClientMutationID)
		}
		return recordedDelivery(rec)
	}
	if recorded {
		m.InstanceID = rec.Instance
	}
	proof := &appwire.SessionActorProof{CallerRef: sender.Ref, Actor: appwire.SessionActor{Kind: "peer"}}
	fresh, err := o.admitSessionMessage(ctx, appwire.ManagerView{Ref: sender.Ref}, m)
	// A refusal of the second attempt does not replace the unknown outcome:
	// the first attempt may have delivered, and the record keeps saying so.
	if recorded && refusedMessage(err) {
		return recordedDelivery(rec)
	}
	if err != nil {
		return none, err
	}
	params := appwire.SessionMessageDeliverParams{
		Ref: m.Ref, ClientMutationID: m.ClientMutationID, Proof: proof, FromName: sender.Name, FromProject: sender.Project, Text: m.Text,
		FromHub:    fromHub,
		Provenance: provenance.WithSessionMessage(m.Provenance, sender.Ref, m.ClientMutationID),
	}
	// instance is the session the delivery was meant for.
	instance := m.InstanceID
	deliver := func() (appwire.SessionMessageResponse, error) {
		source, err := sourceForThread(o.sources, m.Ref, "")
		if err != nil {
			return none, refusedBeforeSend(m.ClientMutationID, err)
		}
		local, ok := source.(*appsource.LocalDaemonSource)
		if !ok {
			return none, appwire.InvalidRequest("session messages reach this hub's own sessions only").NotAccepted(m.ClientMutationID)
		}
		pin := func(reached string) string {
			// A project delivery goes to the instance its listing named, so the
			// session a Clear put behind the ref refuses it as stale.
			if m.ProjectDelivery {
				return m.InstanceID
			}
			instance = o.messageRates.pin(sender.Ref, m.ClientMutationID, reached)
			return instance
		}
		return local.DeliverSessionMessage(ctx, params, pin)
	}
	var response appwire.SessionMessageResponse
	if m.ProjectDelivery {
		// A project delivery never resumes its receiver: it keeps the deletion
		// fence and takes no resume step.
		response, err = withDeletionTargetOwnership(ctx, o.cfg, m.Ref, "", m.ClientMutationID, deliver)
	} else {
		response, err = withSessionResume(ctx, o.cfg, o.sources, m.Ref, m.ClientMutationID, nil, deliver)
	}
	if wire, ok := errors.AsType[appwire.WireError](err); ok && wire.Code == appwire.CodeMethodNotFound {
		err = appwire.InvalidRequest("that session runs an older Evener and must restart before it can receive messages").NotAccepted(m.ClientMutationID)
	}
	if recorded && refusedMessage(err) {
		return recordedDelivery(rec)
	}
	o.releaseRefusedMessageRate(sender.Ref, m.ClientMutationID, fresh, err)
	o.messageRates.record(deliveryRecord{ID: m.ClientMutationID, Sender: sender.Ref, Receiver: m.Ref, Text: m.Text, Instance: instance, Outcome: deliveryOutcomeOf(response, err)})
	return response, err
}

// recordedDelivery answers a delivery from its record: the receipt of one that
// was accepted, the refusal of one that was refused, or the unsettled outcome
// of one that is unknown.
func recordedDelivery(rec deliveryRecord) (appwire.SessionMessageResponse, error) {
	switch rec.Outcome.Kind {
	case deliveryAccepted:
		return appwire.SessionMessageResponse{Delivery: rec.Outcome.Delivery, MessageID: rec.ID}, nil
	case deliveryRefused:
		return appwire.SessionMessageResponse{}, appwire.InvalidRequest(rec.Outcome.Reason).NotAccepted(rec.ID)
	default:
		// The first attempt may have delivered, so the outcome stays unknown;
		// another attempt here would only repeat this answer.
		wire, _ := appwire.Unavailable(rec.Outcome.Reason).WithMutation(rec.ID, appwire.MutationOutcomeUnknown, appwire.RetryDispositionBlocked)
		return appwire.SessionMessageResponse{}, wire
	}
}

// deliveryOutcomeOf is how an attempted delivery ended.
func deliveryOutcomeOf(response appwire.SessionMessageResponse, err error) deliveryOutcome {
	switch {
	case err == nil:
		return deliveryOutcome{Kind: deliveryAccepted, Delivery: response.Delivery}
	case refusedMessage(err):
		return deliveryOutcome{Kind: deliveryRefused, Reason: err.Error()}
	default:
		return deliveryOutcome{Kind: deliveryUnknown, Reason: err.Error()}
	}
}

// liveEntry finds the running session a ref names. A Clear keeps a session's ref
// and changes its ID, so the ref alone does not name the running session.
func (o *sessionOperations) liveEntry(ref string) (hubcore.LiveEntry, bool) {
	for _, entry := range o.cfg.Roster.Listing() {
		if peerRef(entry) == ref {
			return entry, true
		}
	}
	return hubcore.LiveEntry{}, false
}

// validateSessionMessage checks what every session message needs before its
// text is judged: a client mutation ID, and peer messaging switched on.
func (o *sessionOperations) validateSessionMessage(m appwire.SessionMessageRequest) error {
	if m.ClientMutationID == "" {
		return appwire.InvalidParams("a session message needs a clientMutationId")
	}
	if !o.cfg.PeerMessaging {
		return errPeerMessagingOff.NotAccepted(m.ClientMutationID)
	}
	return nil
}

func (o *sessionOperations) validateSessionMessageContent(m appwire.SessionMessageRequest) error {
	if err := o.validateSessionMessage(m); err != nil {
		return err
	}
	if strings.TrimSpace(m.Text) == "" {
		return appwire.InvalidRequest("the message has no text").NotAccepted(m.ClientMutationID)
	}
	if len(m.Text) > maxSessionMessageBytes {
		return appwire.InvalidRequest(fmt.Sprintf("the message is %d bytes and the limit is %d; put larger content in a file and send its path", len(m.Text), maxSessionMessageBytes)).NotAccepted(m.ClientMutationID)
	}
	return nil
}

func (o *sessionOperations) admitSenderMessageRate(senderRef, id string) (bool, error) {
	fresh, admitted := o.messageRates.admit(senderRef, id)
	if !admitted {
		return false, appwire.InvalidRequest(fmt.Sprintf("this session has sent %d messages in %s; wait before sending more", maxSessionMessagesPerWindow, sessionMessageWindow)).NotAccepted(id)
	}
	return fresh, nil
}

// refusedMessage reports whether err says a message was not accepted: a
// receiver's refusal, or the hub's own refusal of a deleted target. A lost
// connection and an unknown outcome do not.
func refusedMessage(err error) bool {
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		return false
	}
	data, _ := appwire.DecodedErrorData(wire.Data)
	return data.MutationOutcome == appwire.MutationOutcomeNotAccepted || data.MutationOutcome == appwire.MutationOutcomeTargetDeleted
}

func (o *sessionOperations) releaseRefusedMessageRate(senderRef, id string, fresh bool, err error) {
	if fresh && refusedMessage(err) {
		o.messageRates.release(senderRef, id)
	}
}

// admitSessionMessage explains why m cannot be sent, or counts it against the
// sender's rate limit and reports whether it is new. A project delivery is
// never counted: its send was charged once at the sending hub. The rate limit
// is last, so a refused message does not use it up.
func (o *sessionOperations) admitSessionMessage(ctx context.Context, caller appwire.ManagerView, m appwire.SessionMessageRequest) (fresh bool, err error) {
	refuse := func(format string, args ...any) (bool, error) {
		return false, appwire.InvalidRequest(fmt.Sprintf(format, args...)).NotAccepted(m.ClientMutationID)
	}
	if err := o.validateSessionMessageContent(m); err != nil {
		return false, err
	}
	ref, err := appwire.ParseRef(m.Ref)
	if err != nil {
		return refuse("%q is not a session ref; job_list with peers lists them", m.Ref)
	}
	if ref.SourceID != appwire.LocalSourceID {
		return refuse("session messages reach this hub's own sessions only")
	}
	if m.Ref == caller.Ref {
		return refuse("a session cannot message itself")
	}
	if _, err := o.resolve(ctx, m.Ref); err != nil {
		return refuse("%s is not a top-level session on this hub", m.Ref)
	}
	decisions, err := searchDecisions(o.cfg)
	if err != nil {
		return false, err
	}
	now := time.Now()
	if live, ok := o.liveEntry(m.Ref); ok {
		if live.Crashed {
			return refuse("that session crashed and its user has to resume it")
		}
		if liveEntryArchived(o.cfg, live, decisions, now) {
			return refuse("that session is archived")
		}
	} else {
		if past, ok := o.cfg.Past.FindForRead(o.cfg.Past.CurrentSession(ref.ThreadID)); ok && pastArchived(past, decisions, now) {
			return refuse("that session is archived")
		}
		if m.ProjectDelivery {
			return refuse("that session is not running")
		}
	}
	if m.ProjectDelivery {
		return false, nil
	}
	return o.admitSenderMessageRate(caller.Ref, m.ClientMutationID)
}
