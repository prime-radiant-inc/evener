package hubcore

import (
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/hubapi"
)

// attentionLevel maps a normalized UI state plus its pending facts to an
// attention level. Only an actionable condition puts a session in needs_you: a
// pending question, awaited answer, or approval, a warning, or a restart. A
// resting session reporting awaiting with no pending question or awaited
// answer is finished and rests idle (#2629).
func attentionLevel(normalized string, askPending, approvalPending, awaitingAnswer bool) string {
	if hubapi.NeedsAction(normalized, askPending, approvalPending, awaitingAnswer) {
		return "needs_you"
	}
	switch normalized {
	case "active":
		return "working"
	case "errored":
		return "error"
	default:
		return "idle"
	}
}

// promotedAttentionLevel is attentionLevel plus the one escalation-promotion
// rule: a blocked sandbox-exemption escalation (M7) needs the human NOW, but
// it blocks mid-turn so the daemon status is still "active" (level
// "working"). A pending escalation promotes any non-error level to
// needs_you — additive to any other reason, and it never downgrades an
// "error" level. hubapi.AttentionState states that rule once, for this and
// for the tree's Live order and project rollups. DeriveAttention's summary
// below and BuildTree's needs-you tier (tree.go) both call this single
// function for their inclusion decision, so a live session can never light
// one without the other; see AttentionSummary's doc.
func promotedAttentionLevel(normalized string, askPending, pendingEscalation, awaitingAnswer bool) string {
	return attentionLevel(normalized, askPending, pendingEscalation, awaitingAnswer)
}

// wakeSourceArmed reports whether a live entry owns anything that can wake
// its session: a non-terminal non-agent job (a managed background shell —
// a detached shell leaves no job record, so nothing here can see one), a
// live child (an active or awaiting child state, or a running tally), or an
// armed watch on the session's own row. A child that rests idle or whose
// state the daemon did not report never counts — liveness is not activity —
// and ChildWatches never counts: those watches wake the child, and the
// child's row carries them.
func wakeSourceArmed(entry LiveEntry) bool {
	for _, job := range entry.RunningJobs {
		if isDelegateJob(job.JobType) || terminalJobStatus(job.Status) {
			continue
		}
		return true
	}
	if entry.Subagents.Running > 0 {
		return true
	}
	for _, state := range entry.RunningSubagentStates {
		if state == appwire.ThreadStatusActive || state == appwire.ThreadStatusAwaiting {
			return true
		}
	}
	for _, watch := range entry.Watches {
		if watch.Active {
			return true
		}
	}
	return false
}

// waitingRest reports whether a resting session is waiting: nothing needs a
// person (attentionLevel idle), its turn ended (idle or a bare awaiting rest),
// and a wake source is armed. DeriveAttention's waiting level and the Live
// tier's order share this rule so a waiting row ranks as in flight everywhere.
func waitingRest(state, level string, wakeArmed bool) bool {
	return level == "idle" && (state == "idle" || state == "awaiting") && wakeArmed
}

// tierEligible reports whether a session belongs to the tier-eligible
// population both DeriveAttention's summary and BuildTree's needs-you tier
// (tree.go) draw from: top-level — neither a subagent nor a fork-superseded
// parent nested under its active continuation (roots) — and not manually
// archived, by its own decision or by the decision on the project that owns
// it. A subagent is one its persisted meta says so or one a live entry
// reports as its running child (runningSubagents, see RunningSubagentIDs), so
// a subagent whose meta is missing is still excluded. A live session that
// neither source names is top-level and unarchived by definition. One
// function, both callers, so population membership can't become two
// independently-maintained copies again — the same failure mode
// promotedAttentionLevel above already fixed for state promotion.
//
// The project half reads the manual decision only, not Live's whole
// SessionArchived rule: needs_you never decays with age (see DeriveAttention
// below), while Live drops an age-archived row. An archived project is a
// clearing verb for every session under it, and Live already honours it, so
// skipping it here left the badge and the tier claiming a session the rail
// no longer listed.
func tierEligible(entry LiveEntry, roots *RootIndex, runningSubagents map[string]bool, decisions map[ArchiveKey]bool) bool {
	// Nobody can answer a session on a host out of reach.
	if entry.HostOffline {
		return false
	}
	sessionID := entry.SessionID
	if roots.IsSubagent(sessionID) || runningSubagents[sessionID] || roots.IsNested(sessionID) {
		return false
	}
	// Archive suppression: only an explicit user archive decision clears
	// attention — archive is a clearing verb (spec v5, round-4 A4/B7).
	if d := decisionFor(decisions, SessionDecisionID(decisions, sessionID, entry.WorkspaceRef)); d != nil && *d {
		return false
	}
	// The owning source's project decision clears too: LiveSessionArchived
	// already drops such a row from Live, so keeping it here would light a
	// count and a band for a session no section can show.
	if projectArchivedDecision(decisions, entry.Project.ID, []string{liveEntrySource(entry)}) {
		return false
	}
	return true
}

// NewAttentionSources builds the root index and meta lookup DeriveAttention
// constructs per call, so a path deriving more than once over the same metas
// — the hub wake derives the watcher's attention with archive decisions and
// the roster's without — pays for them once and serves every derive through
// DeriveAttentionFromRoots. The lookup reads through pointers into metas:
// finish every derive before mutating or reallocating the slice, or later
// derives observe the change.
func NewAttentionSources(metas []schema.SessionMeta) (*RootIndex, func(id string) (schema.SessionMeta, bool)) {
	metaByID := make(map[string]*schema.SessionMeta, len(metas))
	for i := range metas {
		metaByID[metas[i].ID] = &metas[i]
	}
	return NewRootIndex(metas), func(id string) (schema.SessionMeta, bool) {
		if m, ok := metaByID[id]; ok {
			return *m, true
		}
		return schema.SessionMeta{}, false
	}
}

// DeriveAttention computes the attention map + summary over the same inputs
// BuildTree consumes. Only tier-eligible sessions (live, top-level, not
// manually archived — tierEligible above) carry attention; everything else
// is absent from the map (equivalently: idle). tierEligible is the same call
// BuildTree's needs-you tier filter in tree.go uses, so population
// membership can't drift between the two. The sidebar's 14-day age-based
// auto-archive deliberately does NOT apply here, because needs_you never
// decays (spec v5): a stale-but-live awaiting session stays in the badge
// just as it stays in the tier. Cheap by construction — in-memory inputs
// only, no disk, no BuildTree (spec v5 watcher section).
func DeriveAttention(metas []schema.SessionMeta, live []LiveEntry, decisions map[ArchiveKey]bool) (map[string]appwire.AttentionEntry, appwire.AttentionSummary) {
	roots, meta := NewAttentionSources(metas)
	return DeriveAttentionFromRoots(roots, meta, live, decisions)
}

// DeriveAttentionFromRoots is DeriveAttention over a prebuilt sources pair
// from NewAttentionSources.
func DeriveAttentionFromRoots(roots *RootIndex, meta func(id string) (schema.SessionMeta, bool), live []LiveEntry, decisions map[ArchiveKey]bool) (map[string]appwire.AttentionEntry, appwire.AttentionSummary) {
	runningSubagents := RunningSubagentIDs(live)
	out := make(map[string]appwire.AttentionEntry, len(live))
	var sum appwire.AttentionSummary
	publishedAt := time.Now().UnixMilli()
	for _, le := range live {
		if le.SessionID == "" {
			continue
		}
		if !tierEligible(le, roots, runningSubagents, decisions) {
			continue
		}
		state := NormalizeState(le.Status)
		level := promotedAttentionLevel(state, le.PendingAsk, le.PendingEscalation, le.AwaitingAnswer)
		// A resting session with an armed wake source is waiting, not idle:
		// its turn ended, but something it owns will wake it
		// (wakeSourceArmed), while no person is needed. Only an idle rest
		// and a bare awaiting rest qualify — needs_you, error and working
		// outrank waiting, and an ended or never-loaded session rests for
		// good no matter what its last probe still listed.
		if waitingRest(state, level, wakeSourceArmed(le)) {
			level = "waiting"
		}
		e := appwire.AttentionEntry{
			ID:              le.SessionID,
			Level:           level,
			AskPending:      le.PendingAsk,
			ApprovalPending: le.PendingEscalation,
			AwaitingAnswer:  le.AwaitingAnswer,
			NeedsResponse:   hubapi.NeedsResponse(state, le.PendingAsk, le.AwaitingAnswer),
			PublishedAt:     publishedAt,
		}
		if le.PendingAsk {
			e.PendingQuestion = appwire.ClonePendingQuestion(le.PendingQuestion)
			e.AskPageable = le.Capabilities.AskFence
			if pending := le.PendingAskState; pending != nil {
				e.AskBootGeneration, e.AskRevision = pending.BootGeneration, pending.Revision
				e.CompositeList = append([]appwire.PendingAskCall(nil), pending.Calls...)
				e.CompositeTotal, e.CalllessCount = pending.CompositeTotal, pending.CalllessCount
			}
		}
		if m, ok := meta(le.SessionID); ok {
			e.Title = nodeTitle(m, nodeKind(m))
			e.Project = projectName(m)
		} else {
			e.Title = ShortID(le.SessionID)
		}
		out[le.SessionID] = e
		switch level {
		case "needs_you":
			sum.NeedsYou++
		case "error":
			sum.Error++
		case "working":
			sum.Working++
		case "waiting":
			sum.Waiting++
		}
	}
	return out, sum
}

// AttentionWatcher diffs successive attention maps and emits one payload per
// changed set. The first tick seeds silently (hub restart must not re-notify —
// spec v5). Not safe for concurrent Tick calls; the caller owns a single loop.
type AttentionWatcher struct {
	prev   map[string]appwire.AttentionEntry
	seeded bool
	emit   func(appwire.AttentionChangedPayload)
}

// NewAttentionWatcher wires the emit callback (BroadcastAll in production,
// a recorder in tests).
func NewAttentionWatcher(emit func(appwire.AttentionChangedPayload)) *AttentionWatcher {
	return &AttentionWatcher{emit: emit}
}

// Tick diffs cur against the previous map and emits transitions, including
// disappearances (session gone ⇒ level "idle").
func (w *AttentionWatcher) Tick(cur map[string]appwire.AttentionEntry, sum appwire.AttentionSummary) {
	if !w.seeded {
		w.prev = cur
		w.seeded = true
		return
	}
	var changed []appwire.AttentionChanged
	for id, e := range cur {
		prev, had := w.prev[id]
		if !had || prev.Level != e.Level || prev.AskPending != e.AskPending || prev.ApprovalPending != e.ApprovalPending ||
			prev.NeedsResponse != e.NeedsResponse || prev.AwaitingAnswer != e.AwaitingAnswer {
			pl := "idle"
			if had {
				pl = prev.Level
			}
			changed = append(changed, appwire.AttentionChanged{AttentionEntry: e, PrevLevel: pl})
		}
	}
	for id, prev := range w.prev {
		if _, still := cur[id]; !still {
			// Built from the labels only, so every pending flag clears.
			gone := appwire.AttentionEntry{ID: prev.ID, Title: prev.Title, Project: prev.Project, Level: "idle"}
			changed = append(changed, appwire.AttentionChanged{AttentionEntry: gone, PrevLevel: prev.Level})
		}
	}
	w.prev = cur
	if len(changed) == 0 {
		return
	}
	w.emit(appwire.AttentionChangedPayload{Changed: changed, Summary: sum})
}
