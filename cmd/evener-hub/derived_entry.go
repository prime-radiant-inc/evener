package hub

import (
	"context"
	"errors"
	"io/fs"
	"os"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
)

// threadReadEntry is the entry a history read answers from: the saved one, or
// for a delegate whose metadata file cannot be read the one its root's journal
// proves. Only reads may use it. Whatever sends to, resumes, forks, renames,
// archives or deletes a session looks it up through pastEntryForRead or
// savedEntryForRead, which find no such delegate.
func threadReadEntry(ctx context.Context, cfg hubcore.WebConfig, params appwire.ThreadReadParams) (hubcore.PastEntry, bool) {
	if entry, ok := savedEntryForRead(ctx, cfg, params); ok {
		return entry, true
	}
	return derivedEntryForRead(ctx, cfg, params)
}

// admitsSavedRead reports whether a saved entry can answer a read no daemon
// admits.
func admitsSavedRead(cfg hubcore.WebConfig, params appwire.ThreadReadParams) bool {
	if entry, ok := pastEntryForRead(cfg, params); ok && entry.Row().ID != "" {
		return true
	}
	_, ok := derivedEntryForRead(context.Background(), cfg, params)
	return ok
}

// derivedEntryForRead makes the entry of a delegate whose metadata file cannot
// be read, in memory only. The delegate must have its transcript in exactly one
// project folder the index already knows, and the delegate journal of its root
// must name it (agent.SavedDelegateMeta). A session the index holds is never
// derived.
//
// A miss tests one path per known project and lists no directory, so a client
// may go on asking for a session nobody has.
func derivedEntryForRead(ctx context.Context, cfg hubcore.WebConfig, params appwire.ThreadReadParams) (hubcore.PastEntry, bool) {
	if cfg.Past == nil {
		return hubcore.PastEntry{}, false
	}
	id, ok := localPastThreadID(params)
	if !ok {
		return hubcore.PastEntry{}, false
	}
	id = savedSessionID(cfg, params.Ref, id)
	if identifier.ValidateSessionID(id) != nil {
		return hubcore.PastEntry{}, false
	}
	if _, indexed := cfg.Past.FindIndexed(id); indexed {
		return hubcore.PastEntry{}, false
	}
	stateDir := ""
	for _, dir := range cfg.Past.StateDirs() {
		_, err := os.Lstat(schema.SessionTranscriptPath(dir, id))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil || stateDir != "" {
			return hubcore.PastEntry{}, false
		}
		stateDir = dir
	}
	if stateDir == "" {
		return hubcore.PastEntry{}, false
	}
	meta, err := agent.SavedDelegateMeta(ctx, stateDir, id)
	if err != nil {
		return hubcore.PastEntry{}, false
	}
	return hubcore.NewDerivedPastEntry(meta, stateDir), true
}

// derivedEntryForFollowUp is derivedEntryForRead for a request that reads what
// an earlier history read named: the rest of an item, an image, an HTML
// display. No deletion fence stands in front of such a request, and an
// unfinished deletion can leave a delegate's transcript behind without its
// metadata, so a delegate whose deletion has begun is not found.
func derivedEntryForFollowUp(ctx context.Context, cfg hubcore.WebConfig, params appwire.ThreadReadParams) (hubcore.PastEntry, bool) {
	entry, ok := derivedEntryForRead(ctx, cfg, params)
	if !ok || deletionFenceError(cfg, "", entry.Row().ID, "") != nil {
		return hubcore.PastEntry{}, false
	}
	return entry, true
}

// threadReadOwner is restartRequiredDaemon for a read.
func threadReadOwner(ctx context.Context, cfg hubcore.WebConfig, ref, threadID string) (hubcore.LiveEntry, bool, error) {
	return threadReadOwnerIn(ctx, cfg, hubThreadFactsFor(ctx, cfg).viewOf(), ref, threadID)
}

// threadReadOwnerIn is lookupDaemonOwnerIn for a read. The ownership walk stops
// at a delegate whose metadata cannot be read, but the journal that proves such
// a delegate also names its root, and the daemon that owns the root owns it.
// An unverified claim on the delegate itself keeps the walk's own answer.
func threadReadOwnerIn(ctx context.Context, cfg hubcore.WebConfig, view rosterView, ref, threadID string) (hubcore.LiveEntry, bool, error) {
	owner, required, err := lookupDaemonOwnerIn(ctx, cfg, view, ref, threadID, false)
	if owner.SessionID != "" {
		return owner, required, err
	}
	id := deletionThreadID(ref, threadID)
	entry, ok := derivedEntryForRead(ctx, cfg, appwire.ThreadReadParams{ThreadID: id})
	if !ok || view.unconfirmedFor(id) {
		return owner, required, err
	}
	return lookupDaemonOwnerIn(ctx, cfg, view, "", entry.Row().JobTreeRootSessionID, false)
}

// threadReadAbsence is rosterEstablishesAbsence for a read.
func threadReadAbsence(ctx context.Context, cfg hubcore.WebConfig, params appwire.ThreadReadParams) bool {
	return establishesAbsence(ctx, cfg, params, threadReadOwnerIn)
}
