package hub

import (
	"cmp"
	"context"
	"errors"
	"fmt"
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
	// maxLineageSessionMessages ends an exchange no user turn has renewed. It
	// stays below the lineage's own bound, past which older entries are lost.
	maxLineageSessionMessages = 10
	// The rate limit catches exchanges whose lineage was lost on the way, such
	// as through a file or a job.
	maxSessionMessagesPerWindow = 20
	sessionMessageWindow        = 10 * time.Minute
)

// sessionMessageRates counts each sender's recent messages. It lives in memory:
// a hub restart starts every sender afresh.
type sessionMessageRates struct {
	mu   sync.Mutex
	sent map[string][]sentSessionMessage
	now  func() time.Time
}

type sentSessionMessage struct {
	id string
	at time.Time
	// receiver is the session instance the message was first sent to, empty
	// until a delivery is attempted. A Clear gives the same ref a new instance,
	// which never saw the message ID.
	receiver string
}

// admit records message id from sender, or reports that the sender has used up
// its window. A retry of a recorded message is always admitted, and is not
// fresh.
func (r *sessionMessageRates) admit(sender, id string) (fresh, admitted bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if r.now != nil {
		now = r.now()
	}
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
	sender := appwire.SessionMessageSender{Ref: caller.Ref, Name: caller.Ref}
	if entry, ok := o.liveEntry(caller.Ref); ok {
		peer := o.peerFromEntry(caller.Ref, entry, nil)
		sender.Name, sender.Project = peer.Name, peer.Project
	}
	if ref, err := appwire.ParseRef(m.Ref); err == nil && ref.SourceID != appwire.LocalSourceID {
		return o.messageAcross(ctx, ref, sender, m)
	}
	return o.deliverMessage(ctx, sender, m)
}

// deliverMessage hands a message to one of this hub's own sessions, resuming a
// receiver whose process has exited.
func (o *sessionOperations) deliverMessage(ctx context.Context, sender appwire.SessionMessageSender, m appwire.SessionMessageRequest) (appwire.SessionMessageResponse, error) {
	var none appwire.SessionMessageResponse
	proof := &appwire.SessionActorProof{CallerRef: sender.Ref, Actor: appwire.SessionActor{Kind: "peer"}}
	fresh, err := o.admitSessionMessage(ctx, appwire.ManagerView{Ref: sender.Ref}, m)
	if err != nil {
		return none, err
	}
	params := appwire.SessionMessageDeliverParams{
		Ref: m.Ref, ClientMutationID: m.ClientMutationID, Proof: proof, FromName: sender.Name, FromProject: sender.Project, Text: m.Text,
		Provenance: provenance.WithSessionMessage(m.Provenance, sender.Ref, m.ClientMutationID),
	}
	response, err := withSessionResume(ctx, o.cfg, o.sources, m.Ref, m.ClientMutationID, nil, func() (appwire.SessionMessageResponse, error) {
		source, err := sourceForThread(o.sources, m.Ref, "")
		if err != nil {
			return none, refusedBeforeSend(m.ClientMutationID, err)
		}
		local, ok := source.(*appsource.LocalDaemonSource)
		if !ok {
			return none, appwire.InvalidRequest("session messages reach this hub's own sessions only").NotAccepted(m.ClientMutationID)
		}
		return local.DeliverSessionMessage(ctx, params, func(instance string) string {
			return o.messageRates.pin(sender.Ref, m.ClientMutationID, instance)
		})
	})
	if wire, ok := errors.AsType[appwire.WireError](err); ok && wire.Code == appwire.CodeMethodNotFound {
		err = appwire.InvalidRequest("that session runs an older Evener and must restart before it can receive messages").NotAccepted(m.ClientMutationID)
	}
	o.releaseRefusedMessageRate(sender.Ref, m.ClientMutationID, fresh, err)
	return response, err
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

func (o *sessionOperations) validateSessionMessageContent(m appwire.SessionMessageRequest) error {
	if m.ClientMutationID == "" {
		return appwire.InvalidParams("a session message needs a clientMutationId")
	}
	if !o.cfg.PeerMessaging {
		return errPeerMessagingOff.NotAccepted(m.ClientMutationID)
	}
	if strings.TrimSpace(m.Text) == "" {
		return appwire.InvalidRequest("the message has no text").NotAccepted(m.ClientMutationID)
	}
	if len(m.Text) > maxSessionMessageBytes {
		return appwire.InvalidRequest(fmt.Sprintf("the message is %d bytes and the limit is %d; put larger content in a file and send its path", len(m.Text), maxSessionMessageBytes)).NotAccepted(m.ClientMutationID)
	}
	if provenance.SessionMessages(m.Provenance) >= maxLineageSessionMessages {
		return appwire.InvalidRequest(fmt.Sprintf("this exchange has reached %d messages without its users; continue without a reply or ask your user", maxLineageSessionMessages)).NotAccepted(m.ClientMutationID)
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

func (o *sessionOperations) releaseRefusedMessageRate(senderRef, id string, fresh bool, err error) {
	if !fresh || err == nil {
		return
	}
	if wire, ok := errors.AsType[appwire.WireError](err); ok {
		if data, _ := appwire.DecodedErrorData(wire.Data); data.MutationOutcome == appwire.MutationOutcomeNotAccepted {
			o.messageRates.release(senderRef, id)
		}
	}
}

// admitSessionMessage explains why m cannot be sent, or counts it against the
// sender's rate limit and reports whether it is new. The rate limit is last, so
// a refused message does not use it up.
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
	} else if past, ok := o.cfg.Past.FindForRead(o.cfg.Past.CurrentSession(ref.ThreadID)); ok && pastArchived(past, decisions, now) {
		return refuse("that session is archived")
	}
	return o.admitSenderMessageRate(caller.Ref, m.ClientMutationID)
}
