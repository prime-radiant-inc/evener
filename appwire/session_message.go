package appwire

import "primeradiant.com/evener/agent/provenance"

// SessionMessageRequest sends text to another session. From is empty when a
// session sends it: the hub names the sender from the session's connection.
type SessionMessageRequest struct {
	Ref              string             `json:"ref"`
	ClientMutationID string             `json:"clientMutationId"`
	Text             string             `json:"text"`
	Provenance       *provenance.Causal `json:"provenance,omitempty"`
	// From is set only between hubs, by the sender's own hub.
	From *SessionMessageSender `json:"from,omitempty"`
}

// SessionMessageSender is the sending hub's own record of a sender. Ref is
// local to that hub; the receiving hub qualifies it.
type SessionMessageSender struct {
	Ref     string `json:"ref"`
	Name    string `json:"name"`
	Project string `json:"project,omitempty"`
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
