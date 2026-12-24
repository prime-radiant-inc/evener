package appwire

import "primeradiant.com/evener/agent/provenance"

// SessionMessageRequest sends text to another session on the caller's hub. It
// has no sender field: the hub names the sender from the caller's connection.
type SessionMessageRequest struct {
	Ref              string             `json:"ref"`
	ClientMutationID string             `json:"clientMutationId"`
	Text             string             `json:"text"`
	Provenance       *provenance.Causal `json:"provenance,omitempty"`
}

// SessionMessageDeliverParams is the hub's delivery of one session's message to
// the daemon of another. Proof names the sender; FromName and FromProject are
// the hub's own record of it.
type SessionMessageDeliverParams struct {
	Ref                string             `json:"ref"`
	ExpectedInstanceID string             `json:"expectedInstanceId"`
	ClientMutationID   string             `json:"clientMutationId"`
	Proof              *SessionActorProof `json:"proof"`
	FromName           string             `json:"fromName"`
	FromProject        string             `json:"fromProject,omitempty"`
	Text               string             `json:"text"`
	Provenance         *provenance.Causal `json:"provenance,omitempty"`
}

// SessionMessageResponse reports an accepted message.
type SessionMessageResponse struct {
	Delivery  SessionMessageDelivery `json:"delivery"`
	MessageID string                 `json:"messageId"`
}

// SessionMessageDelivery tells a sender when the receiving session will read
// an accepted message.
type SessionMessageDelivery string

const (
	// SessionMessageNextStep: the receiver is working and reads the message at
	// its next steering point.
	SessionMessageNextStep SessionMessageDelivery = "next_step"
	// SessionMessageWoken: the receiver was idle and starts a turn for it.
	SessionMessageWoken SessionMessageDelivery = "woken"
	// SessionMessageWaitingForUser: a question to the receiver's user is
	// pending; the message joins the turn that carries the answer.
	SessionMessageWaitingForUser SessionMessageDelivery = "waiting_for_user"
	// SessionMessageStoppedByUser: the user stopped the receiver; the message
	// waits until they start it again.
	SessionMessageStoppedByUser SessionMessageDelivery = "stopped_by_user"
)
