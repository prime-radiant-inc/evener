package conversation

import (
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// CopyVoicePresentationAssociation clones src's presentation evidence and input
// identity onto dst.
func CopyVoicePresentationAssociation(dst *schema.Turn, src schema.Turn) {
	dst.VoicePresentation = appwire.CloneVoicePresentation(src.VoicePresentation)
	dst.VoicePresentationInputID = src.VoicePresentationInputID
}
