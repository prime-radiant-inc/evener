package hub

import (
	"context"

	agentsandbox "primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// The scratch root is the third boundary the doc routes serve beside the
// working directory and the retained artifacts directory, found from the
// session's recorded meta the same way the archiving removal path finds its
// tree; see resolveSessionFile for the shared serving rule.

// loadSessionMetaForScratch reads the recorded meta the scratch resolver
// consults for a session the roster is running. It is a variable so the
// decode-count tests can observe this path: it sits beside the PastIndex seam,
// and a direct call would be invisible to that counter.
var loadSessionMetaForScratch = schema.LoadSessionMeta

// sessionScratchRoot is the local session's named scratch directory, or ""
// when this hub serves none for it. The argument may be a session id or the
// stable workspace ref a thread keeps across Clear; a scratch belongs to the
// same session identity the artifacts root does, so it resolves through the
// same scope. A remote session names no local path.
func sessionScratchRoot(ctx context.Context, cfg hubcore.WebConfig, ref string) string {
	stateDir, session, ok := docSessionScope(ctx, cfg, ref)
	if !ok {
		return ""
	}
	// A session the roster is not running has its meta in the past index's
	// cache already; reading that copy keeps a list of finished sessions
	// from re-reading and re-decoding one meta file per thread. A roster-live
	// session keeps the fresh disk read — a resume under a restarted daemon
	// may have rewritten the recorded scratch temp base — and the worst a
	// stale cached copy can do is name a base that holds no directory, which
	// answers no root rather than a wrong one.
	if !hubThreadFactsFor(ctx, cfg).liveSessionOrSubagent(session) && cfg.Past != nil {
		if entry, found := cfg.Past.FindIndexed(session); found {
			meta, err := entry.MetaFor()
			if err != nil {
				// A stopped session's metadata file can be unreadable while
				// its scratch directory is retained. The resident row carries
				// the recorded scratch base and identity, so it answers the same
				// directory the unreadable meta would have.
				return scratchDirFromMeta(entry.Row().Meta())
			}
			return scratchDirFromMeta(meta)
		}
	}
	meta, err := loadSessionMetaForScratch(stateDir, session)
	if err != nil {
		return ""
	}
	return scratchDirFromMeta(meta)
}

// scratchDirFromMeta answers the scratch directory meta's session names when
// one exists on disk. Both identity components come from the meta itself —
// the tree through RestoredScratchTreeRoot, the directory's owning session
// through RestoredScratchDirSession, which resolves the owner a delegate
// that shares its parent's environment records — and the bases are the ones
// the allocator chooses between and the removal path reclaims from: the temp
// dir the session's daemon recorded, this process's own, then the user cache
// dir. The first directory the session's own user allocated wins — real,
// symlink-free, and owned, both the tree and the directory, the same
// validation allocation applies before creating one — so a planted tree under
// the session's names on a shared base serves nothing.
func scratchDirFromMeta(meta schema.SessionMeta) string {
	if schema.ValidateSessionID(meta.ID) != nil {
		return ""
	}
	treeRoot := meta.RestoredScratchTreeRoot()
	owner := meta.RestoredScratchDirSession()
	for _, base := range agentsandbox.SessionScratchTreeBases(meta.ScratchTempDir) {
		dir := agentsandbox.SessionScratchDirPath(base, treeRoot, owner)
		if dir == "" {
			continue
		}
		if agentsandbox.SessionScratchDirOwned(dir) {
			return dir
		}
	}
	return ""
}

// scratchDocTarget resolves an absolute request path against the session's
// scratch directory for the doc routes: retainedDocTarget's shared rule over
// the fence, containment and miss classification, with sessionScratchRoot as
// the root this hub serves.
func scratchDocTarget(ctx context.Context, cfg hubcore.WebConfig, session, rel string) (root, abs string, contained, ok bool) {
	return retainedDocTarget(ctx, cfg, session, rel, sessionScratchRoot)
}
