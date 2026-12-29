package agent

import "primeradiant.com/evener/agent/internal/admission"

// The session binds the admission inbox's opaque image payload to the
// attachment type it publishes.
type (
	queuedInput     = admission.Input[ImageAttachment]
	steeringMessage = admission.Steering[ImageAttachment]
)
