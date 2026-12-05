package appwire

import (
	"encoding/json"
	"strings"
)

type HTMLDebugViewport struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}
type HTMLDebugRequest struct {
	CallID      string            `json:"callId"`
	SnapshotRef string            `json:"snapshotRef"`
	Javascript  string            `json:"javascript"`
	Viewport    HTMLDebugViewport `json:"viewport"`
	DeadlineMS  int64             `json:"deadlineMs"`
}

func (p HTMLDebugRequest) valid() bool {
	id, ok := strings.CutPrefix(p.SnapshotRef, "html:")
	return ok && len(id) == 64 && strings.Trim(id, "0123456789abcdef") == "" && len(p.CallID) > 0 && len(p.CallID) <= 512 && len(p.Javascript) <= 65536 && p.Viewport.Width > 0 && p.Viewport.Height > 0 && p.Viewport.Width <= 4000 && p.Viewport.Height <= 4000 && p.DeadlineMS > 0
}

type HTMLDebugResult struct {
	SnapshotRef string          `json:"snapshot_ref"`
	OK          bool            `json:"ok"`
	Value       json.RawMessage `json:"value,omitempty"`
	Reason      string          `json:"reason,omitempty"`
	Console     []string        `json:"console,omitempty"`
	Errors      []string        `json:"errors,omitempty"`
	ElapsedMS   int64           `json:"elapsed_ms"`
	Truncated   bool            `json:"truncated"`
}
