package appwire

import "primeradiant.com/evener/agent/provenance"

// SessionMessageRequest sends text to another session. From is empty when a
// session sends it: the hub names the sender from the session's connection.
type SessionMessageRequest struct {
	Ref              string `json:"ref"`
	ClientMutationID string `json:"clientMutationId"`
	Text             string `json:"text"`
	// ToProject sends to the other running sessions of the caller's project
	// in place of one receiver. Ref must then be empty.
	ToProject  bool               `json:"toProject,omitempty"`
	Provenance *provenance.Causal `json:"provenance,omitempty"`
	// From is set only between hubs, by the sender's own hub.
	From *SessionMessageSender `json:"from,omitempty"`
	// ProjectDelivery and InstanceID are set only between hubs, for a
	// delivery the hub sends on a listed receiver's behalf. ProjectDelivery
	// marks it as one delivery of a project send, and InstanceID is the
	// session instance the listing named, since a Clear keeps a ref and
	// changes the session behind it.
	ProjectDelivery bool   `json:"projectDelivery,omitempty"`
	InstanceID      string `json:"instanceId,omitempty"`
}

// SessionMessageSender is the sending hub's own record of a sender. Ref is
// local to that hub; the receiving hub qualifies it. Hub is the name the
// sending hub goes by on the receiver, for the receiver to show beside the
// sender; it is absent for a sender on the receiver's own hub.
type SessionMessageSender struct {
	Ref     string `json:"ref"`
	Name    string `json:"name"`
	Project string `json:"project,omitempty"`
	Hub     string `json:"hub,omitempty"`
}

// SessionMessageDeliverParams is the hub's delivery of one session's message to
// the daemon of another. Proof names the sender; FromName and FromProject are
// the hub's own record of it, and FromHub names the hub that sent it when the
// delivering hub knows that.
type SessionMessageDeliverParams struct {
	Ref                string             `json:"ref"`
	ExpectedInstanceID string             `json:"expectedInstanceId"`
	ClientMutationID   string             `json:"clientMutationId"`
	Proof              *SessionActorProof `json:"proof"`
	FromName           string             `json:"fromName"`
	FromProject        string             `json:"fromProject,omitempty"`
	FromHub            string             `json:"fromHub,omitempty"`
	Text               string             `json:"text"`
	Provenance         *provenance.Causal `json:"provenance,omitempty"`
}

// SessionMessageResponse reports an accepted message. A send to one session
// reports Delivery and MessageID. Project is the receipt of a send to the
// caller's project; it is absent when ToProject is not set.
type SessionMessageResponse struct {
	Delivery  SessionMessageDelivery `json:"delivery"`
	MessageID string                 `json:"messageId"`
	Project   *SessionProjectReceipt `json:"project,omitempty"`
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

// SessionProjectReceipt reports a send to the caller's project with one entry
// per receiver. The lists come first and the summary last, because the tool
// result cap keeps the end of a long result: Counts stays exact for every
// bucket when the lists do not survive. Unknown lists the receivers whose
// delivery was sent and whose outcome is unresolved. Unreachable names each
// host the sending hub could not reach; its sessions are not listed one by
// one. MessageID is the caller's client mutation ID, and KnownRecord says
// whether the hub answered from its record of the send that ID names.
type SessionProjectReceipt struct {
	Delivered    []SessionProjectDelivered    `json:"delivered,omitempty"`
	NotDelivered []SessionProjectNotDelivered `json:"notDelivered,omitempty"`
	Unknown      []string                     `json:"unknown,omitempty"`
	Unreachable  []SessionProjectUnreachable  `json:"unreachable,omitempty"`
	Counts       SessionProjectCounts         `json:"counts"`
	Scope        SessionCallerScope           `json:"scope"`
	MessageID    string                       `json:"messageId"`
	KnownRecord  bool                         `json:"knownRecord"`
}

// SessionProjectDelivered is one receiver that accepted the message. Delivery
// takes the same values a single message's delivery does.
type SessionProjectDelivered struct {
	Ref      string `json:"ref"`
	Delivery string `json:"delivery"`
}

// SessionProjectNotDelivered is one receiver that did not accept the message,
// with the reason.
type SessionProjectNotDelivered struct {
	Ref    string `json:"ref"`
	Reason string `json:"reason"`
}

// SessionProjectUnreachable is one host whose sessions are missing from the
// receipt, with the reason.
type SessionProjectUnreachable struct {
	Host   string `json:"host"`
	Reason string `json:"reason"`
}

// SessionProjectCounts is the size of each receipt list.
type SessionProjectCounts struct {
	Delivered    int `json:"delivered"`
	NotDelivered int `json:"notDelivered"`
	Unknown      int `json:"unknown"`
	Unreachable  int `json:"unreachable"`
}
