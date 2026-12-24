package appwire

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
