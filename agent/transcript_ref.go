package agent

import (
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/schema"
)

// encodeRef builds an opaque transcript ref using the shared session-ref
// dialect (see agent/internal/bucketref). An empty projectID
// means the current bucket (local:<id>); otherwise proj:<projectID>:<id>.
// Parsing refs back apart and resolving them to stored transcripts live in
// internal/transcriptsearch.
func encodeRef(projectID, sessionID string) string {
	if projectID == "" {
		return bucketref.LocalScheme + sessionID
	}
	return bucketref.ProjScheme + projectID + ":" + sessionID
}

// transcriptPath builds the path to a transcript JSONL file.
func transcriptPath(bucketDir, sessionID string) string {
	return schema.SessionTranscriptPath(bucketDir, sessionID)
}
