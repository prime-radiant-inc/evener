package agent

import (
	"slices"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

func attachVoicePresentation(turn *schema.Turn, presentation *appwire.VoicePresentationContext, mutationID string) {
	if presentation == nil {
		return
	}
	turn.VoicePresentation = appwire.CloneVoicePresentation(presentation)
	turn.VoicePresentationInputID = "client:" + mutationID
}

func latestVoicePresentationTurn(history []schema.Turn) schema.Turn {
	for _, turn := range slices.Backward(history) {
		if turn.VoicePresentation != nil {
			return turn
		}
	}
	return schema.Turn{}
}

func copyVoicePresentationAssociation(dst *schema.Turn, src schema.Turn) {
	dst.VoicePresentation = appwire.CloneVoicePresentation(src.VoicePresentation)
	dst.VoicePresentationInputID = src.VoicePresentationInputID
}
