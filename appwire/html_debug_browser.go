package appwire

import (
	"encoding/json"
	"strings"
)

// HTMLDebugBrowserParams addresses a browser operation to a single local session
// on the receiving peer. Payload is the bounded claim or observation envelope.
type HTMLDebugBrowserParams struct {
	SessionID string          `json:"sessionId"`
	Action    string          `json:"action"`
	Payload   json.RawMessage `json:"payload"`
}

type HTMLDebugBrowserClaim struct {
	RunID       string            `json:"runId"`
	ClaimToken  string            `json:"claimToken"`
	SnapshotRef string            `json:"snapshotRef"`
	Javascript  string            `json:"javascript"`
	Viewport    HTMLDebugViewport `json:"viewport"`
	DeadlineMS  int64             `json:"deadlineMs"`
}

// A claim is present only if the owner assigned work. A result submission
// returns the disposition only, never another client's task.
type HTMLDebugBrowserResponse struct {
	Status int                    `json:"status"`
	Claim  *HTMLDebugBrowserClaim `json:"claim,omitempty"`
}

// Valid checks owner-provided lengths and identifiers before the controller
// offers work to its browser. Deadline enforcement remains on the owner.
func (c HTMLDebugBrowserClaim) Valid() bool {
	validID := func(s string) bool {
		return len(s) >= 16 && len(s) <= 128 && strings.Trim(s, "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ-_") == ""
	}
	return validID(c.RunID) && validID(c.ClaimToken) && (HTMLDebugRequest{CallID: c.RunID, SnapshotRef: c.SnapshotRef, Javascript: c.Javascript, Viewport: c.Viewport, DeadlineMS: c.DeadlineMS}).valid()
}
