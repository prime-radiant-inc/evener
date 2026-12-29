package transcriptview

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestLargestTranscriptExpansionPrefixHandlesUTF8EncodingTransitions(t *testing.T) {
	t.Parallel()
	raw := []byte("€€€")
	envelope := MarkdownEnvelope{
		TranscriptRef: "local:test",
		Format:        FormatMarkdown,
		ContentType:   "text/markdown",
		Meta:          MarkdownMeta{TurnsTotal: 1, TurnsRendered: 1},
		Expansion: &TurnExpansion{
			ExpandTurn: 0,
			TotalBytes: 100,
			Encoding:   "utf8",
			Data:       string(raw),
		},
		Continuation: &TurnContinuation{ExpandTurn: 0, OffsetBytes: len(raw)},
	}
	three := transcriptEnvelopeWithExpansionBytes(envelope, raw[:3])
	encodedThree, err := json.MarshalIndent(three, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	padding := HardCapChars - len(encodedThree)
	if padding <= 0 {
		t.Fatalf("test envelope metadata unexpectedly exceeds cap: %d", len(encodedThree))
	}
	envelope.Content = strings.Repeat("x", padding)

	best, err := largestTranscriptExpansionPrefix(envelope, raw, HardCapChars)
	if err != nil {
		t.Fatalf("size UTF-8 expansion: %v", err)
	}
	if best != 3 {
		t.Fatalf("largest fitting expansion prefix = %d, want 3-byte UTF-8 boundary", best)
	}
}
