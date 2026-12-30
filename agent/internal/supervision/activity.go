// Package supervision owns the activity clock and capacity shared by a live session tree.
package supervision

import (
	"strings"
	"sync/atomic"
)

// JobActivityClock orders activity snapshots across one live session tree.
// A job starting or finishing and a change in tree shape both invalidate a
// continuation. The revision carries no lifecycle or authorization state.
type JobActivityClock struct {
	rootSessionID string
	revision      atomic.Uint64
}

func NewJobActivityClock(rootSessionID string) *JobActivityClock {
	if strings.TrimSpace(rootSessionID) == "" {
		return nil
	}
	return &JobActivityClock{rootSessionID: rootSessionID}
}

func (c *JobActivityClock) RootID(fallback string) string {
	if c != nil && strings.TrimSpace(c.rootSessionID) != "" {
		return c.rootSessionID
	}
	return strings.TrimSpace(fallback)
}

func (c *JobActivityClock) Revision() uint64 {
	if c == nil {
		return 0
	}
	return c.revision.Load()
}

func (c *JobActivityClock) NextRevision() (string, uint64, bool) {
	if c == nil || strings.TrimSpace(c.rootSessionID) == "" {
		return "", 0, false
	}
	return c.rootSessionID, c.revision.Add(1), true
}

// EnsureAtLeast restores a persisted revision without rewinding a live tree.
func (c *JobActivityClock) EnsureAtLeast(revision uint64) uint64 {
	if c == nil {
		return 0
	}
	for {
		current := c.revision.Load()
		if current >= revision {
			return current
		}
		if c.revision.CompareAndSwap(current, revision) {
			return revision
		}
	}
}
