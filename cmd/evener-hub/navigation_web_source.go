package hub

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/hubapi"
)

// navigationSubagentParent names a session's navigation ancestor. Local hops
// follow stable workspace identities, persisted subagents, fork continuations
// and live in-process children, including crash-retained workspace identities.
// A remote hub resolves its own ancestry; the controller owns placement here.
func (w *WebServer) navigationSubagentParent(ctx context.Context, ref string) (parent, kind string, err error) {
	parsed, err := appwire.ParseRef(ref)
	if err != nil {
		return "", "", err
	}
	if parsed.SourceID != appwire.LocalSourceID {
		return w.navigationRemoteAncestor(ctx, parsed)
	}
	id := parsed.ThreadID
	if w.cfg.Roster != nil {
		for _, entry := range w.cfg.Roster.Snapshot().Live {
			if entry.SessionID != id {
				continue
			}
			workspace, err := appwire.ParseRef(hubcore.LiveRowRef(entry))
			if err == nil && workspace.SourceID == appwire.LocalSourceID && workspace.String() != ref {
				return workspace.String(), "session", nil
			}
		}
	}
	if w.cfg.Past != nil {
		if entry, ok := w.cfg.Past.FindIndexed(id); ok {
			row := entry.Row()
			if conversation := row.Ref().String(); conversation != ref {
				return conversation, "session", nil
			}
			switch {
			case row.IsSubagent && row.ParentSessionID != "":
				return row.ParentSessionID, "subagent", nil
			case row.ForkLabel != "":
				// The tree attaches the original under the latest continuation.
				continuation := ""
				for _, candidate := range w.cfg.Past.Rows() {
					if candidate.ParentSessionID == id && !candidate.IsSubagent {
						continuation = candidate.ID
					}
				}
				return continuation, "fork", nil
			}
			return "", "", nil
		}
	}
	if w.cfg.Roster != nil {
		for _, entry := range w.cfg.Roster.Snapshot().Live {
			if !entry.Crashed && entry.SessionID != "" && slices.Contains(entry.RunningSubagentIDs, id) {
				return entry.SessionID, "subagent", nil
			}
		}
	}
	if entry, ok := derivedEntryForRead(ctx, w.cfg, appwire.ThreadReadParams{ThreadID: id}); ok {
		return entry.Row().ParentSessionID, "subagent", nil
	}
	return "", "", nil
}

// navigationRemoteAncestor performs one bounded location read, never a thread
// list or an activity walk. The source's navigation owner distinguishes gone
// from unavailable and resolves fork placement as well as subagent ancestry.
func (w *WebServer) navigationRemoteAncestor(ctx context.Context, ref appwire.Ref) (string, string, error) {
	if w.sources == nil {
		return "", "", nil
	}
	source, exists := w.sources.Source(ref.SourceID)
	if !exists {
		return "", "", nil
	}
	remote, ok := source.(*appsource.RemoteHubSource)
	if !ok || !remote.Online() {
		return "", "", appwire.SessionUnavailable("navigation source unavailable")
	}
	localRef := appwire.Ref{SourceID: appwire.LocalSourceID, ThreadID: ref.ThreadID}.String()
	params, err := json.Marshal(appwire.NavigationReadParams{Resource: "location", Ref: localRef, RepresentationVersion: 3})
	if err != nil {
		return "", "", err
	}
	var raw json.RawMessage
	if err := remote.AdminCall(ctx, appwire.MethodEvenerNavigationRead, params, &raw); err != nil {
		return "", "", err
	}
	// Removal or re-registration while the read was in flight retires its
	// authority. Never use the old source's answer under its replacement.
	if current, exists := w.sources.Source(ref.SourceID); !exists || current != source {
		return "", "", appwire.SessionUnavailable("navigation source changed")
	}
	var response appwire.NavigationReadResponse
	if err := json.Unmarshal(raw, &response); err != nil {
		return "", "", err
	}
	if response.Status == "gone" {
		return "", "", nil
	}
	if response.Status != "ok" || response.Representation != appwire.NavigationRepresentationSnapshot {
		return "", "", appwire.Unavailable("remote location snapshot unavailable")
	}
	var snapshot hubapi.NavigationSnapshot
	if err := json.Unmarshal(response.Data, &snapshot); err != nil {
		return "", "", err
	}
	if err := snapshot.Validate("location"); err != nil {
		return "", "", err
	}
	var location hubapi.NavigationSessionLocation
	if err := json.Unmarshal(snapshot.Metadata, &location); err != nil {
		return "", "", err
	}
	root, err := appwire.ParseRef(location.TopLevelRef)
	if err != nil || root.SourceID != appwire.LocalSourceID || location.Ref != localRef {
		return "", "", appwire.Unavailable("remote location identity mismatch")
	}
	if location.TopLevel && root.String() == localRef {
		return "", "", appwire.Unavailable("remote navigation root not indexed")
	}
	for _, entity := range snapshot.Entities {
		var session hubapi.NavigationSessionSummary
		if err := json.Unmarshal(entity.Value, &session); err != nil {
			return "", "", err
		}
		if session.Ref == localRef && (session.Kind == "subagent" || session.Kind == "fork" || (location.TopLevel && session.Kind == "session")) {
			return appwire.Ref{SourceID: ref.SourceID, ThreadID: root.ThreadID}.String(), session.Kind, nil
		}
	}
	return "", "", appwire.Unavailable("remote location session unavailable")
}

// webNavigationSource takes a fresh deep snapshot at the service clock. It
// takes no cached tree: tier classification and scheduler boundaries must
// agree exactly at 24h and 14d.
type webNavigationSource struct{ web *WebServer }

func (s webNavigationSource) Revision() navigationSourceRevision {
	if s.web == nil {
		return navigationSourceRevision{}
	}
	var revision navigationSourceRevision
	if s.web.cfg.Inputs != nil {
		revision.Inputs = s.web.cfg.Inputs.Load()
	}
	if s.web.cfg.RemoteThreadCache != nil {
		revision.Remote = s.web.cfg.RemoteThreadCache.Generation()
	}
	return revision
}

func (s webNavigationSource) Capture(ctx context.Context, generation string, now time.Time) (navigationSourceSnapshot, error) {
	if s.web == nil {
		return navigationSourceSnapshot{}, errors.New("navigation web source is unavailable")
	}
	var stats navigationBuildStats
	phaseStart := time.Now()
	snapshot := s.web.navigationSnapshot(ctx)
	stats.Inputs, stats.Resolve = time.Since(phaseStart), snapshot.resolveDuration
	if err := ctx.Err(); err != nil {
		return navigationSourceSnapshot{}, err
	}
	decisions := s.web.archiveDecisions()
	// Keep the legacy adapter on the exact same seam as the established endpoint;
	// in particular, test and compatibility fixtures replace these functions.
	phaseStart = time.Now()
	tree := hubBuildNavigationTree(snapshot.metas, snapshot.live, decisions, snapshot.sessionProjects())
	stats.Tree = time.Since(phaseStart)
	stats.countNavigationSessions(snapshot.metas, snapshot.live, tree)
	// The adapter keeps the tree and inputs seams for fixture injection;
	// its one attention derive is the single-call shape, so it stays a direct
	// DeriveAttention call — that keeps the single-derive API in production
	// use. The derive seam belongs to the wake, whose fixture-injected derive
	// passes the shared sources pair.
	_, attention := hubcore.DeriveAttention(snapshot.metas, snapshot.live, decisions)
	favorites, err := s.web.favoriteDecisions()
	if err != nil {
		return navigationSourceSnapshot{}, err
	}
	assignments, err := s.web.pinSectionAssignments()
	if err != nil {
		return navigationSourceSnapshot{}, err
	}
	sections, err := s.web.pinSections()
	if err != nil {
		return navigationSourceSnapshot{}, err
	}
	// The seen store is nil-safe: an unconfigured hub reads as no store, and
	// no row is unseen.
	seen, err := s.web.cfg.SessionSeen.Snapshot()
	if err != nil {
		return navigationSourceSnapshot{}, err
	}
	authority, subagents := s.web.favoriteAuthorityForReferences(snapshot, referencedSessionIDs(favorites, assignments))
	favoriteView := hubcore.ClassifyFavoriteDecisions(favorites, authority).Presentation
	assignments, sections = dropSubagentPins(assignments, sections, subagents)
	pinView := classifySessionPins(assignments, authority)
	assignments = canonicalPinAssignments(assignments, pinView)
	inputs := navigationBuildInputsFromTreeSnapshot(generation, 0, tree, s.web.apiTreeSources(), attention, snapshot.live, favoriteView, projectFavoritePresentation(favoriteView), sections, assignments, snapshot.acpThreadIDs)
	inputs.SessionSeen = seen
	inputs.SessionProjects = snapshot.recordedSessionProjects()
	inputs.OrdinarySubagents = hubcore.RunningSubagentIDs(snapshot.live)
	for _, meta := range snapshot.metas {
		if meta.Manager {
			delete(inputs.OrdinarySubagents, meta.ID)
		} else if meta.IsSubagent {
			inputs.OrdinarySubagents[meta.ID] = true
		}
	}
	for _, entry := range snapshot.live {
		if entry.Manager {
			delete(inputs.OrdinarySubagents, entry.SessionID)
		}
	}
	inputs.DeletesChildren = snapshot.deletesChildren
	for _, ref := range snapshot.remoteRenameable {
		inputs.Renameable[ref] = true
	}
	// Retained rows and saved metadata remain positive read evidence during
	// an incomplete ownership scan. They cannot authorize local daemon writes.
	if snapshot.ownershipErr != nil {
		for id := range inputs.Renameable {
			if isLocalRouteID(id) {
				inputs.Renameable[id] = false
			}
		}
	}
	return navigationSourceSnapshot{Inputs: inputs, NextBoundary: navigationSnapshotBoundary(tree, now), Stats: stats}, nil
}

func navigationSnapshotBoundary(tree hubcore.Tree, now time.Time) time.Time {
	var nearest time.Time
	consider := func(updated time.Time) {
		if updated.IsZero() {
			return
		}
		for _, age := range []time.Duration{24 * time.Hour, 14 * 24 * time.Hour} {
			boundary := updated.Add(age)
			if boundary.After(now) && (nearest.IsZero() || boundary.Before(nearest)) {
				nearest = boundary
			}
		}
	}
	var visit func([]hubcore.TreeNode)
	visit = func(rows []hubcore.TreeNode) {
		for _, row := range rows {
			consider(row.UpdatedAt)
			visit(row.Children)
		}
	}
	visit(tree.Live)
	visit(tree.NeedsYou)
	for _, project := range append(append([]hubcore.TreeProject(nil), tree.Projects...), tree.ArchivedProjects...) {
		for _, tier := range []string{"current", "recent", "archived"} {
			rows, _ := project.TierRows(tier)
			visit(rows)
		}
	}
	return nearest
}
