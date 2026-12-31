package agent

import (
	"primeradiant.com/evener/agent/schema"
)

// transcriptPath builds the path to a transcript JSONL file.
func transcriptPath(bucketDir, sessionID string) string {
	return schema.SessionTranscriptPath(bucketDir, sessionID)
}
