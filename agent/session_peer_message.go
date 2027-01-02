package agent

import (
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/appwire"
)

// PeerMessage is one message another session on the hub sent this one. The hub
// supplies every field but Text from its own records of the sender; FromHub
// names the hub that sent the message when it came from another hub.
type PeerMessage struct {
	ID          string
	FromRef     string
	FromName    string
	FromProject string
	FromHub     string
	Text        string
	Provenance  *provenance.Causal
}

// AcceptPeerMessage durably accepts or replays one message from another
// session, then wakes this session to read it when the user has not asked it to
// wait.
func (s *Session) AcceptPeerMessage(m PeerMessage) (appwire.SessionMessageDelivery, error) {
	release, err := s.beginRetirementMutation("input")
	if err != nil {
		return "", err
	}
	defer release()
	if err := s.ensureClientMutationStore(); err != nil {
		return "", NormalizeClientMutationError(m.ID, err)
	}
	delivery, err := m.accept(s.clientMutations, admission.PeerReceiverState{
		AskPending: s.HasPendingAsk(),
		Working:    s.State() == SessionProcessing,
	})
	// A write that reports an error can still have committed, so the live
	// queue follows the journal either way.
	s.reflectDurableClientSteering()
	s.wakeForPendingSteering()
	return delivery, err
}

// AcceptPeerMessage durably accepts or replays one message from another
// session. The owning worker claims it with ClaimNextTurn. askPending is the
// worker's own knowledge that a question to the user is waiting.
func (s *HeadlessClientMutationStore) AcceptPeerMessage(m PeerMessage, askPending bool) (appwire.SessionMessageDelivery, error) {
	var delivery appwire.SessionMessageDelivery
	err := s.WithStoreLock(func(store *mutationstore.Store) error {
		var acceptErr error
		delivery, acceptErr = m.accept(store, admission.PeerReceiverState{AskPending: askPending})
		return acceptErr
	})
	return delivery, err
}

func (m PeerMessage) accept(store *mutationstore.Store, receiver admission.PeerReceiverState) (appwire.SessionMessageDelivery, error) {
	delivery, err := admission.AcceptPeerMessage(store, admission.PeerMessage{
		ID: m.ID, FromName: m.FromName, FromProject: m.FromProject, FromHub: m.FromHub,
		FromRef: m.FromRef, Text: m.Text, Provenance: m.Provenance,
	}, receiver)
	return delivery, NormalizeClientMutationError(m.ID, err)
}

// RefuseClearWithUnreadPeerMessage reports a conflict while another session's
// accepted message is unread. The client-visible queue leaves those messages
// out, so nothing else stops a Clear from dropping one.
func (s *Session) RefuseClearWithUnreadPeerMessage() error {
	if err := s.ensureClientMutationStore(); err != nil {
		return err
	}
	snapshot := s.clientMutations.Snapshot()
	return admission.RefuseClearWithUnreadPeerMessage(&snapshot)
}
