package hub

import (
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
}

// admit records message id for sender, or reports that the sender has used up
// its window. A retry of a recorded message is always admitted.
func (r *sessionMessageRates) admit(sender, id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if r.now != nil {
		now = r.now()
	}
	recent := slices.DeleteFunc(r.sent[sender], func(m sentSessionMessage) bool { return now.Sub(m.at) > sessionMessageWindow })
	known := slices.ContainsFunc(recent, func(m sentSessionMessage) bool { return m.id == id })
	admitted := known || len(recent) < maxSessionMessagesPerWindow
	if admitted && !known {
		recent = append(recent, sentSessionMessage{id: id, at: now})
	}
	if r.sent == nil {
		r.sent = map[string][]sentSessionMessage{}
	}
	r.sent[sender] = recent
	return admitted
}

// message delivers one session's text to another, resuming a receiver whose
// process has exited. Every fact about the sender comes from its authenticated
// binding and the roster.
func (o *sessionOperations) message(ctx context.Context, caller appwire.ManagerView, m appwire.SessionMessageRequest) (appwire.SessionMessageResponse, error) {
	var none appwire.SessionMessageResponse
	proof, err := sessionInputProof(ctx, caller.Ref)
	if err != nil {
		return none, err
	}
	proof.Actor = appwire.SessionActor{Kind: "peer"}
	if m.ClientMutationID == "" {
		return none, appwire.InvalidParams("a session message needs a clientMutationId")
	}
	if err := o.sessionMessageRefusal(ctx, caller, m); err != nil {
		return none, err
	}
	params := appwire.SessionMessageDeliverParams{
		Ref: m.Ref, ClientMutationID: m.ClientMutationID, Proof: proof, FromName: caller.Ref, Text: m.Text,
		Provenance: provenance.WithSessionMessage(m.Provenance, caller.Ref, m.ClientMutationID),
	}
	for _, entry := range o.cfg.Roster.Listing() {
		if peerRef(entry) == caller.Ref {
			sender := o.peerFromEntry(entry)
			params.FromName, params.FromProject = sender.Name, sender.Project
			break
		}
	}
	response, err := withSessionResume(ctx, o.cfg, o.sources, m.Ref, m.ClientMutationID, nil, func() (appwire.SessionMessageResponse, error) {
		source, err := sourceForThread(o.sources, m.Ref, "")
		if err != nil {
			return none, err
		}
		local, ok := source.(*appsource.LocalDaemonSource)
		if !ok {
			return none, appwire.InvalidRequest("session messages reach this hub's own sessions only").NotAccepted(m.ClientMutationID)
		}
		return local.DeliverSessionMessage(ctx, params)
	})
	if wire, ok := errors.AsType[appwire.WireError](err); ok && wire.Code == appwire.CodeMethodNotFound {
		return none, appwire.InvalidRequest("that session runs an older Evener and must restart before it can receive messages").NotAccepted(m.ClientMutationID)
	}
	return response, err
}

// sessionMessageRefusal explains why m cannot be sent, or returns nil. The rate
// limit is last, so a refused message does not use it up.
func (o *sessionOperations) sessionMessageRefusal(ctx context.Context, caller appwire.ManagerView, m appwire.SessionMessageRequest) error {
	refuse := func(format string, args ...any) error {
		return appwire.InvalidRequest(fmt.Sprintf(format, args...)).NotAccepted(m.ClientMutationID)
	}
	if !o.cfg.PeerMessaging {
		return refuse("peer messaging is off on this hub (peer_messaging in hub.toml)")
	}
	if strings.TrimSpace(m.Text) == "" {
		return refuse("the message has no text")
	}
	if len(m.Text) > maxSessionMessageBytes {
		return refuse("the message is %d bytes and the limit is %d; put larger content in a file and send its path", len(m.Text), maxSessionMessageBytes)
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
		return err
	}
	now := time.Now()
	if live, ok := o.cfg.Roster.Find(ref.ThreadID); ok {
		if live.Crashed {
			return refuse("that session crashed and its user has to resume it")
		}
		if hubcore.LiveSessionArchived(decisions, live, now, now) {
			return refuse("that session is archived")
		}
	} else if past, ok := o.cfg.Past.FindForRead(ref.ThreadID); ok && pastArchived(past, decisions, now) {
		return refuse("that session is archived")
	}
	if provenance.SessionMessages(m.Provenance) >= maxLineageSessionMessages {
		return refuse("this exchange has reached %d messages without its users; continue without a reply or ask your user", maxLineageSessionMessages)
	}
	if !o.messageRates.admit(caller.Ref, m.ClientMutationID) {
		return refuse("this session has sent %d messages in %s; wait before sending more", maxSessionMessagesPerWindow, sessionMessageWindow)
	}
	return nil
}
