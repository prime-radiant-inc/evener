package hub

import (
	"context"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// hubThreadFacts answers the roster and provider questions a thread projection
// asks. A thread/list request stamps every row it merges, so asking the roster
// per row makes the request O(rows×roster). requestThreadFacts binds one
// publication and indexes the two multi-entry lookups stamping performs;
// liveThreadFacts answers each question through the live roster instead, which
// is what a single-thread read asks for.
//
// A request binds its facts as a context value (withHubThreadFacts) so every
// helper that stamps a row answers from the same publication, with the same
// index, no matter how deep in the past-row construction it sits.
type hubThreadFacts struct {
	cfg       hubcore.WebConfig
	view      rosterView
	subagents map[string]hubcore.LiveEntry
	voice     bool
	voiceSet  bool
}

func liveThreadFacts(cfg hubcore.WebConfig) *hubThreadFacts {
	return &hubThreadFacts{cfg: cfg, view: liveRosterView(cfg.Roster)}
}

// requestThreadFacts binds the publication one request stamps all its rows
// from. Live is the publication's own read-only listing; byRef and the
// subagent owners are indexes built once, so a row's answers are lookups.
func requestThreadFacts(cfg hubcore.WebConfig) *hubThreadFacts {
	f := liveThreadFacts(cfg)
	if cfg.Roster == nil {
		return f
	}
	snapshot, owners := cfg.Roster.SnapshotWithSubagentOwners()
	f.view = rosterViewOf(snapshot)
	f.view.byRef = make(map[string]hubcore.LiveEntry, len(snapshot.Live))
	for _, entry := range snapshot.Live {
		if entry.Crashed {
			continue
		}
		ref := localSpawnWorkspaceRef(entry.Entry)
		if ref == "" {
			continue
		}
		if _, ok := f.view.byRef[ref]; !ok {
			f.view.byRef[ref] = entry
		}
	}
	f.subagents = owners
	return f
}

type hubThreadFactsKey struct{}

func withHubThreadFacts(ctx context.Context, f *hubThreadFacts) context.Context {
	return context.WithValue(ctx, hubThreadFactsKey{}, f)
}

// hubThreadFactsFor returns the facts the request bound for its rows. A caller
// that bound none — a single-thread read — gets a live view, so the seams that
// script the roster still script it.
func hubThreadFactsFor(ctx context.Context, cfg hubcore.WebConfig) *hubThreadFacts {
	if f, ok := ctx.Value(hubThreadFactsKey{}).(*hubThreadFacts); ok && f != nil {
		return f
	}
	return liveThreadFacts(cfg)
}

// requestThreadFactsFor answers with the publication the caller already bound,
// or binds one. Discovery stamps rows through the list core and again after
// paging; reusing its binding keeps both passes on one publication and one
// index build.
func requestThreadFactsFor(ctx context.Context, cfg hubcore.WebConfig) *hubThreadFacts {
	if f, ok := ctx.Value(hubThreadFactsKey{}).(*hubThreadFacts); ok && f != nil && f.view.fromSnapshot {
		return f
	}
	return requestThreadFacts(cfg)
}

// viewOf is the roster view the facts answer ownership questions from.
func (f *hubThreadFacts) viewOf() rosterView {
	return f.view
}

// liveForThread mirrors liveDaemonForThread: the session-keyed answer first,
// then the workspace-ref route. A bound request answers both from its indexes.
func (f *hubThreadFacts) liveForThread(threadID string) (hubcore.LiveEntry, bool) {
	if f.cfg.Roster == nil && !f.view.fromSnapshot {
		return hubcore.LiveEntry{}, false
	}
	return f.view.liveForThread(threadID)
}

func (f *hubThreadFacts) owner(threadID string) forkThreadOwner {
	entry, live := f.liveForThread(threadID)
	return forkThreadOwner{entry: entry, live: live}
}

func (f *hubThreadFacts) find(session string) (hubcore.LiveEntry, bool) {
	return f.view.find(session)
}

func (f *hubThreadFacts) subagentOwner(session string) (hubcore.LiveEntry, bool) {
	if session == "" {
		return hubcore.LiveEntry{}, false
	}
	if f.view.fromSnapshot {
		entry, ok := f.subagents[session]
		return entry, ok
	}
	if f.cfg.Roster == nil {
		return hubcore.LiveEntry{}, false
	}
	return f.cfg.Roster.SubagentOwner(session)
}

func (f *hubThreadFacts) subagentActive(session string) bool {
	if session == "" {
		return false
	}
	if f.view.fromSnapshot {
		_, ok := f.subagents[session]
		return ok
	}
	return f.cfg.Roster != nil && f.cfg.Roster.IsSubagentActive(session)
}

// subagentState is the status the live daemon owning session reports for it,
// matching Roster.SubagentState without the per-row roster walk.
func (f *hubThreadFacts) subagentState(session string) (string, bool) {
	owner, ok := f.subagentOwner(session)
	if !ok {
		return "", false
	}
	return owner.RunningSubagentStates[session], true
}

func (f *hubThreadFacts) unconfirmed(threadID string) bool {
	return f.viewOf().unconfirmedFor(threadID)
}

func (f *hubThreadFacts) ownershipError() error {
	return f.viewOf().ownershipError()
}

// liveSessionOrSubagent reports whether the roster runs this session either as
// a daemon's own session or as its in-process child.
func (f *hubThreadFacts) liveSessionOrSubagent(session string) bool {
	if entry, ok := f.find(session); ok && !entry.Crashed {
		return true
	}
	return f.subagentActive(session)
}

func (f *hubThreadFacts) voiceAvailable() bool {
	if !f.voiceSet {
		f.voice = hubHasOpenAIVoice(f.cfg)
		f.voiceSet = true
	}
	return f.voice
}
