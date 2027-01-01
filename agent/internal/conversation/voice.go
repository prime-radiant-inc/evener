package conversation

import (
	"slices"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// AttachVoicePresentation binds spoken-input presentation evidence to turn as
// its own clone and names the client mutation that supplied it.
func AttachVoicePresentation(turn *schema.Turn, presentation *appwire.VoicePresentationContext, mutationID string) {
	if presentation == nil {
		return
	}
	turn.VoicePresentation = appwire.CloneVoicePresentation(presentation)
	turn.VoicePresentationInputID = "client:" + mutationID
}

// LatestVoicePresentationTurn returns the newest turn in history carrying
// voice presentation evidence, or the zero turn when none does.
func LatestVoicePresentationTurn(history []schema.Turn) schema.Turn {
	for _, turn := range slices.Backward(history) {
		if turn.VoicePresentation != nil {
			return turn
		}
	}
	return schema.Turn{}
}

// CopyVoicePresentationAssociation clones src's presentation evidence and input
// identity onto dst.
func CopyVoicePresentationAssociation(dst *schema.Turn, src schema.Turn) {
	dst.VoicePresentation = appwire.CloneVoicePresentation(src.VoicePresentation)
	dst.VoicePresentationInputID = src.VoicePresentationInputID
}
