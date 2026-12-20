package hubcore

import (
	"sort"
	"strings"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars"
)

// SessionOrderKey is a session's position in the rail's order: newest first by
// update (or creation) time, then creation time, then title and ID. Title
// and ID compare trimmed and case-folded, and the raw text breaks a folded
// tie, so the order is total.
type SessionOrderKey struct {
	Updated time.Time
	Created time.Time
	Title   string
	ID      string
}

// SessionOrderLess reports whether a sorts before b in the rail's order.
func SessionOrderLess(a, b SessionOrderKey) bool {
	au := OrderUpdatedAt(a.Updated, a.Created)
	bu := OrderUpdatedAt(b.Updated, b.Created)
	if !au.Equal(bu) {
		return au.After(bu)
	}
	return ProjectSessionOrderLess(a, b)
}

// ProjectSessionOrderLess reports whether a sorts before b in a project's
// session list: newest creation first, then title, then ID. Update time is not
// part of the key, so a running session keeps its row instead of moving to the
// top whenever it is touched.
func ProjectSessionOrderLess(a, b SessionOrderKey) bool {
	ac := OrderCreatedAt(a.Created, a.Updated)
	bc := OrderCreatedAt(b.Created, b.Updated)
	if !ac.Equal(bc) {
		return ac.After(bc)
	}
	if cmp := compareOrderText(a.Title, b.Title); cmp != 0 {
		return cmp < 0
	}
	return compareOrderText(a.ID, b.ID) < 0
}

func OrderUpdatedAt(updated, created time.Time) time.Time {
	if !updated.IsZero() {
		return updated
	}
	return created
}

func OrderCreatedAt(created, updated time.Time) time.Time {
	if !created.IsZero() {
		return created
	}
	return updated
}

func compareOrderText(a, b string) int {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	af := strings.ToLower(a)
	bf := strings.ToLower(b)
	if af < bf {
		return -1
	}
	if af > bf {
		return 1
	}
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func sessionMetaOrderKey(m schema.SessionMeta) SessionOrderKey {
	return SessionOrderKey{
		Updated: m.UpdatedAt,
		Created: m.CreatedAt,
		Title:   sessionMetaOrderTitle(m),
		ID:      m.ID,
	}
}

func sessionMetaOrderTitle(m schema.SessionMeta) string {
	return nodeTitle(m, nodeKind(m))
}

func sessionMetaLess(a, b schema.SessionMeta) bool {
	return SessionOrderLess(sessionMetaOrderKey(a), sessionMetaOrderKey(b))
}

// sessionRowOrderKey is a row's position in the rail's order: the row projects
// onto the meta-shaped ordering rule, so the naming rule stays nodeTitle's alone.
func sessionRowOrderKey(r PastRow) SessionOrderKey {
	return sessionMetaOrderKey(r.Meta())
}

// sessionRowLess reports whether row a sorts before row b in the rail's order.
func sessionRowLess(a, b PastRow) bool {
	return SessionOrderLess(sessionRowOrderKey(a), sessionRowOrderKey(b))
}

// sortSessionMetas orders metas by less, building each meta's order key once
// because building it allocates a truncated title.
func sortSessionMetas(metas []schema.SessionMeta, less func(a, b SessionOrderKey) bool) {
	if len(metas) < 2 {
		return
	}
	keys := make([]SessionOrderKey, len(metas))
	for i, m := range metas {
		keys[i] = sessionMetaOrderKey(m)
	}
	sort.Stable(keyedSessionMetas{metas: metas, keys: keys, less: less})
}

// keyedSessionMetas sorts metas and their precomputed order keys in step.
type keyedSessionMetas struct {
	metas []schema.SessionMeta
	keys  []SessionOrderKey
	less  func(a, b SessionOrderKey) bool
}

func (k keyedSessionMetas) Len() int           { return len(k.metas) }
func (k keyedSessionMetas) Less(i, j int) bool { return k.less(k.keys[i], k.keys[j]) }
func (k keyedSessionMetas) Swap(i, j int) {
	k.metas[i], k.metas[j] = k.metas[j], k.metas[i]
	k.keys[i], k.keys[j] = k.keys[j], k.keys[i]
}

func AppwireThreadLess(a, b appwire.Thread) bool {
	return SessionOrderLess(appwireThreadOrderKey(a), appwireThreadOrderKey(b))
}

// compareFromLess turns a strict weak ordering predicate into the three-way
// result slices.SortFunc wants, keeping every Compare adapter derived from its
// Less predicate.
func compareFromLess[T any](a, b T, less func(a, b T) bool) int {
	if less(a, b) {
		return -1
	}
	if less(b, a) {
		return 1
	}
	return 0
}

// AppwireThreadCompare is the three-way form of AppwireThreadLess for
// slices.SortFunc.
func AppwireThreadCompare(a, b appwire.Thread) int { return compareFromLess(a, b, AppwireThreadLess) }

func appwireThreadOrderKey(thread appwire.Thread) SessionOrderKey {
	title := thread.Name
	if title == "" {
		title = thread.Preview
	}
	if title == "" {
		title = thread.SessionID
	}
	return SessionOrderKey{
		Updated: UnixTime(thread.UpdatedAt),
		Created: UnixTime(thread.CreatedAt),
		Title:   title,
		ID:      envvars.FirstNonEmpty(thread.ID, thread.SessionID),
	}
}

func UnixTime(seconds int64) time.Time {
	if seconds <= 0 {
		return time.Time{}
	}
	return time.Unix(seconds, 0).UTC()
}

func UnixSeconds(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// UnixMilliTime is UnixTime for a Unix-millisecond wire value, such as a
// daemon's lastTurnEndedAt.
func UnixMilliTime(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

// UnixMilliseconds is UnixSeconds in milliseconds.
func UnixMilliseconds(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func liveEntryOrderKey(le LiveEntry, past *PastIndex) SessionOrderKey {
	if past != nil && le.SessionID != "" {
		if entry, ok := past.FindForRead(le.SessionID); ok {
			return sessionRowOrderKey(entry.Row())
		}
	}
	return liveEntryFallbackOrderKey(le)
}

func liveEntryFallbackOrderKey(le LiveEntry) SessionOrderKey {
	id := envvars.FirstNonEmpty(le.SessionID, le.ThreadID, le.Address)
	return SessionOrderKey{
		Updated: le.StartedAt,
		Created: le.StartedAt,
		Title:   id,
		ID:      id,
	}
}

func liveEntryLess(a, b LiveEntry) bool {
	return SessionOrderLess(liveEntryFallbackOrderKey(a), liveEntryFallbackOrderKey(b))
}

// liveEntryCompare is the three-way form of liveEntryLess for slices.SortFunc.
func liveEntryCompare(a, b LiveEntry) int { return compareFromLess(a, b, liveEntryLess) }

func LiveEntryWithPastLess(a, b LiveEntry, past *PastIndex) bool {
	return SessionOrderLess(liveEntryOrderKey(a, past), liveEntryOrderKey(b, past))
}

// LiveEntryWithPastCompare is the three-way form of LiveEntryWithPastLess for
// slices.SortFunc.
func LiveEntryWithPastCompare(a, b LiveEntry, past *PastIndex) int {
	return compareFromLess(a, b, func(a, b LiveEntry) bool { return LiveEntryWithPastLess(a, b, past) })
}

// TreeNodeOrderKey is a tree row's position in the rail's order: the key the
// tree sorts its metas by (sessionMetaOrderKey), read from the row.
func TreeNodeOrderKey(n TreeNode) SessionOrderKey {
	return SessionOrderKey{Updated: n.UpdatedAt, Created: n.CreatedAt, Title: n.Title, ID: n.ID}
}

// TreeNodeLess reports whether tree row a sorts before b in the rail's order.
func TreeNodeLess(a, b TreeNode) bool {
	return SessionOrderLess(TreeNodeOrderKey(a), TreeNodeOrderKey(b))
}

// TreeNodeCompare is the three-way form of TreeNodeLess for slices.SortFunc.
func TreeNodeCompare(a, b TreeNode) int { return compareFromLess(a, b, TreeNodeLess) }

// ProjectTreeNodeLess reports whether tree row a sorts before b in a project's
// session list.
func ProjectTreeNodeLess(a, b TreeNode) bool {
	return ProjectSessionOrderLess(TreeNodeOrderKey(a), TreeNodeOrderKey(b))
}

// ProjectTreeNodeCompare is the three-way form of ProjectTreeNodeLess for
// slices.SortFunc.
func ProjectTreeNodeCompare(a, b TreeNode) int { return compareFromLess(a, b, ProjectTreeNodeLess) }
