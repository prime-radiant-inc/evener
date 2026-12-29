package transcriptview

// MarkdownEnvelope is the wire shape returned for a markdown read. Field
// order follows spec §"Default Response Shape".
type MarkdownEnvelope struct {
	TranscriptRef string            `json:"transcript_ref,omitempty"`
	Format        string            `json:"format"`
	ContentType   string            `json:"content_type"`
	Content       string            `json:"content"`
	Meta          MarkdownMeta      `json:"meta"`
	Expansion     *TurnExpansion    `json:"expansion,omitempty"`
	Continuation  *TurnContinuation `json:"continuation,omitempty"`
}

// TurnExpansion is one byte page of an expanded transcript turn.
type TurnExpansion struct {
	ExpandTurn     int    `json:"expand_turn"`
	OffsetBytes    int    `json:"offset_bytes"`
	BytesReturned  int    `json:"bytes_returned"`
	TotalBytes     int    `json:"total_bytes"`
	Representation string `json:"representation"`
	Encoding       string `json:"encoding"`
	Data           string `json:"data"`
}

// TurnContinuation names the next byte page of an expanded transcript turn.
type TurnContinuation struct {
	ExpandTurn  int `json:"expand_turn"`
	OffsetBytes int `json:"offset_bytes"`
}

// MarkdownMeta is the meta block for a markdown read. It deliberately omits
// session_id, redaction, and raw_formats — those fields were in an older shape
// and are dropped per the current spec.
type MarkdownMeta struct {
	TurnsTotal          int    `json:"turns_total"`
	Range               string `json:"range"`
	TurnsRendered       int    `json:"turns_rendered"`
	Truncated           bool   `json:"truncated"`
	ElidedTurns         int    `json:"elided_turns"`
	SkippedCorruptLines int    `json:"skipped_corrupt_lines,omitempty"`
	RangeWarning        string `json:"range_warning,omitempty"`
}

// FormatMarkdown is the default transcript read format.
const FormatMarkdown = "markdown"

const (
	defaultExpansionBytes = 16 << 10
	// MaxExpansionBytes bounds one expand_turn byte page.
	MaxExpansionBytes               = 64 << 10
	transcriptExpansionReadHint     = "use expand_turn and its continuation for exact bytes"
	jobTranscriptTruncationNotice   = "additional output is not available from this transcript view"
	transcriptV2JSONLRepresentation = "transcript_v2_jsonl"
)
