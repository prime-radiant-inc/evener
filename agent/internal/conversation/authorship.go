package conversation

import (
	"primeradiant.com/evener/agent/schema"
)

// HumanTranscriptAuthorship marks a turn the person wrote.
func HumanTranscriptAuthorship() *schema.TranscriptAuthorship {
	return &schema.TranscriptAuthorship{Author: schema.TranscriptAuthor{Kind: schema.TranscriptAuthorHuman}}
}

// InheritedTranscriptAuthorship copies the authorship a turn was recorded
// with and marks the copy inherited. A turn recorded without authorship is
// copied as an unknown author, never as the person's.
func InheritedTranscriptAuthorship(a *schema.TranscriptAuthorship) *schema.TranscriptAuthorship {
	cloned := a.Clone()
	if cloned == nil {
		cloned = &schema.TranscriptAuthorship{Author: schema.TranscriptAuthor{Kind: schema.TranscriptAuthorUnknown}}
	}
	cloned.Inherited = true
	return cloned
}
