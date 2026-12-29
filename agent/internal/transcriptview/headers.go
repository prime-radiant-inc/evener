package transcriptview

import "fmt"

// LatestResultHeader introduces a delegate_send reply's own result after the
// earlier results it carries, in the tool reply and in transcripts alike.
const LatestResultHeader = "latest result:\n"

// EarlierResultHeader introduces earlier result i (zero-based) of n that a
// delegate_send reply carries, in the tool reply and in transcripts alike.
func EarlierResultHeader(i, n int) string {
	return fmt.Sprintf("earlier result %d of %d, not delivered before:\n", i+1, n)
}
