package hub

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

const (
	searchPastLimit = 20
	// searchInSessionsLimit bounds the sessions the In sessions group lists
	// (S14), as searchPastLimit bounds the ended sessions.
	searchInSessionsLimit = 20
	// searchHitsPerSession bounds each listed session's message hits.
	searchHitsPerSession = 3
)

// hubSearch answers evener/search: the live sessions and the ended ones whose
// ID, title or prompt match (each session once, live when it is live), and,
// with a message index, the sessions whose messages match (S14). Every group
// keeps only the sessions params.Scope admits, and every result says whether
// the rail files it as archived.
func hubSearch(ctx context.Context, cfg hubcore.WebConfig, params appwire.SearchParams, now time.Time) (appwire.SearchResponse, error) {
	kind := params.SessionKind
	if kind != "" && kind != appwire.SearchSessionKindRoot && kind != appwire.SearchSessionKindAll {
		return appwire.SearchResponse{}, appwire.InvalidParams(`sessionKind must be "root" or "all"`)
	}
	scope := params.Scope
	if scope == "" {
		scope = appwire.SearchScopeAll
	}
	if scope != appwire.SearchScopeAll && scope != appwire.SearchScopeLive && scope != appwire.SearchScopeArchived {
		return appwire.SearchResponse{}, appwire.InvalidParams(`scope must be "all", "live" or "archived"`)
	}
	log := hubLogFor(cfg)
	decisions, err := searchDecisions(cfg)
	if err != nil {
		if scope != appwire.SearchScopeAll {
			// Live and Archived filter on the Archived flag; answering them
			// from empty (unavailable) decisions while still claiming the
			// scope was applied would misreport which sessions are archived.
			// All only decorates the flag, so it can still degrade below.
			return appwire.SearchResponse{}, err
		}
		// A broken archive store must not take down ID/title/prompt search,
		// which never depended on one: degrade to "nothing archived by
		// decision" rather than failing the whole query.
		log.Info(fmt.Sprintf("search: archive decisions: %v", err))
		decisions = map[hubcore.ArchiveKey]bool{}
	}
	resp := appwire.SearchResponse{Live: []appwire.SearchResult{}, Past: []appwire.SearchResult{}, Scope: scope, SessionKind: kind}
	q := strings.ToLower(strings.TrimSpace(params.Query))
	var entries []hubcore.LiveEntry
	if cfg.Roster != nil {
		entries = cfg.Roster.List()
		sortLiveForSearch(entries, cfg.Past)
	}
	// Roster-reported lineage: which live sessions are running children, and
	// the live session each was reported by — the only parent link a child
	// has before its meta reaches the past index.
	running := hubcore.RunningSubagentIDs(entries)
	rosterParents := hubcore.RunningSubagentParents(entries)
	// A live session's meta sits in the past index too, so a prompt or
	// working-directory match there lists it here, live. Resolve every live
	// session's own past-index match in one lookup, ahead of the bounded Past
	// fetch, so it is found however far back its entry sits and one search costs
	// one query rather than one per live session (#2873).
	var pastMatched map[string]bool
	if cfg.Past != nil && q != "" {
		ids := make([]string, 0, len(entries))
		for _, le := range entries {
			if le.SessionID != "" {
				ids = append(ids, le.SessionID)
			}
		}
		pastMatched = cfg.Past.MatchIDs(ids, q)
	}
	// Every live session's result, in the Live order, built once for the
	// Live group, the In sessions group, and any grouped subagent's live
	// anchor.
	var live []appwire.SearchResult
	isLive := map[string]bool{}
	liveRefs := map[string]bool{}
	liveResultByID := map[string]appwire.SearchResult{}
	for _, le := range entries {
		if le.SessionID == "" {
			continue
		}
		isLive[le.SessionID] = true
		liveRefs[hubcore.LiveRowRef(le)] = true
		result := liveSearchResult(cfg, le, decisions, now)
		live = append(live, result)
		liveResultByID[le.SessionID] = result
	}
	// Read lineage after the live metadata probes, which can fold an
	// unindexed subagent or fork continuation into the past index.
	var roots *hubcore.RootIndex
	if cfg.Past == nil {
		roots = hubcore.NewRootIndex(nil)
	} else {
		roots = cfg.Past.RootIndex()
	}
	isChild := func(id string) bool { return roots.IsSubagent(id) || running[id] }
	admitSessionKind := func(id string) bool {
		return kind != appwire.SearchSessionKindRoot || (roots.TopLevel(id) && !running[id])
	}
	for _, result := range live {
		id := result.ID
		if q != "" && !strings.Contains(strings.ToLower(id), q) && !strings.Contains(strings.ToLower(result.Title), q) && !pastMatched[id] {
			continue
		}
		// With no explicit scope, Live still omits subagents; Past and
		// indexed message results keep their historical coverage.
		if !admitSessionKind(id) || (kind == "" && isChild(id)) {
			continue
		}
		if searchScopeAdmits(scope, result.Archived, true) {
			resp.Live = append(resp.Live, result)
		}
	}
	// A conversation is one result, under the session that answers for it now:
	// an ended session it left has nowhere of its own to open, and a daemon that
	// serves the conversation already shows it.
	admitPast := func(row hubcore.PastRow) bool {
		return admitSessionKind(row.ID) && !isLive[row.ID] && !liveRefs[row.Ref().String()] && roots.CurrentSession(row.ID) == row.ID
	}
	roster := searchRoster{isLive: isLive, liveResultByID: liveResultByID, running: running, parentOf: rosterParents}
	// The Past group's fetch filters before the limit cuts, so the scope still
	// applies over the whole index and newer out-of-scope or live matches cannot
	// crowd an older in-scope match out of the page. It returns at most
	// searchPastLimit entries, so the whole match set no longer lands in the
	// caller's hands on every query, even an empty one (#2873). A live session's
	// own prompt match is answered separately above, so it never depended on this
	// fetch's width.
	if cfg.Past != nil {
		pastMatches := cfg.Past.SearchAdmitted(q, searchPastLimit, func(e hubcore.PastEntry) bool {
			return admitPast(e.Row()) && searchScopeAdmits(scope, pastArchived(e, decisions, now), false)
		})
		for _, e := range pastMatches {
			resp.Past = append(resp.Past, pastSearchResult(e, decisions, now))
		}
	}
	resp.InSessions, err = searchInSessions(ctx, cfg, params.Query, scope, live, decisions, now, admitSessionKind, admitPast)
	if err != nil {
		// Same reasoning as the archive store above: a flaky message index
		// costs the In sessions group, not the whole query.
		log.Info(fmt.Sprintf("search: message index: %v", err))
		resp.InSessions = nil
	}
	groups := [][]appwire.SearchResult{resp.Past}
	if kind == appwire.SearchSessionKindAll {
		groups = append(groups, resp.Live, resp.InSessions)
	}
	for _, group := range groups {
		for i := range group {
			result := &group[i]
			if isChild(result.ID) {
				result.IsSubagent = true
				result.TopLevel, _ = searchTopLevelFor(cfg, roots, roster, result.ID, decisions, now)
			}
		}
	}
	return resp, nil
}

// searchDecisions is the hub's archive decisions, or none without a store.
func searchDecisions(cfg hubcore.WebConfig) (map[hubcore.ArchiveKey]bool, error) {
	if cfg.Archive == nil {
		return map[hubcore.ArchiveKey]bool{}, nil
	}
	return cfg.Archive.Decisions()
}

// searchScopeAdmits reports whether scope keeps a result with this archived
// flag: Live keeps what the Board's Live section holds, live and not archived;
// Archived keeps every archived session.
func searchScopeAdmits(scope string, archived, live bool) bool {
	switch scope {
	case appwire.SearchScopeLive:
		return live && !archived
	case appwire.SearchScopeArchived:
		return archived
	default:
		return true
	}
}

func liveSearchResult(cfg hubcore.WebConfig, le hubcore.LiveEntry, decisions map[hubcore.ArchiveKey]bool, now time.Time) appwire.SearchResult {
	return appwire.SearchResult{
		ID:              le.SessionID,
		Title:           liveTitle(le.SessionID, cfg.Past),
		State:           hubcore.NormalizeState(le.Status),
		Project:         filepath.Base(le.WorkingDir),
		Age:             "now",
		Ref:             hubRefFromTreeNodeID(le.SessionID).String(),
		AskPending:      le.PendingAsk,
		AwaitingAnswer:  le.AwaitingAnswer,
		ApprovalPending: le.PendingEscalation,
		Archived:        liveEntryArchived(cfg, le, decisions, now),
	}
}

// liveEntryArchived reports whether a roster entry's session is archived, by
// its own or its project's decision or by age.
func liveEntryArchived(cfg hubcore.WebConfig, le hubcore.LiveEntry, decisions map[hubcore.ArchiveKey]bool, now time.Time) bool {
	// A live session with no meta yet has no last activity to age.
	lastActivity := now
	// The roster never carries Project (only the Board's tree-building path
	// resolves one, onto its own local copy search never sees), so
	// LiveSessionArchived would always see it empty and skip the project
	// decision. Fall back to the past entry's state directory, named by its
	// project's ID, the same way pastSearchResult resolves a past entry's.
	archiveEntry := le
	if cfg.Past != nil {
		if pe, ok := cfg.Past.FindForRead(le.SessionID); ok {
			row := pe.Row()
			lastActivity = hubcore.OrderUpdatedAt(row.UpdatedAt, row.CreatedAt)
			if archiveEntry.Project.ID == "" {
				if id, ok := stateDirProjectID(pe.StateDir); ok {
					archiveEntry.Project.ID = id
				}
			}
		}
	}
	return hubcore.LiveSessionArchived(decisions, archiveEntry, lastActivity, now)
}

// liveTitle prefers the generated short session name from metadata, but avoids
// using the full initial prompt as the search result title. If the past index
// does not have the session yet, fall back to a compact session ID.
func liveTitle(id string, past *hubcore.PastIndex) string {
	if past != nil {
		if pe, ok := past.FindForRead(id); ok {
			return pastTitle(pe)
		}
	}
	return hubcore.ShortID(id)
}

func pastTitle(pe hubcore.PastEntry) string {
	meta := pe.Row().Meta()
	if fresh, err := schema.LoadSessionMeta(pe.StateDir, pe.Row().ID); err == nil {
		meta = fresh
	}
	return sessionTitleFromMeta(meta)
}

func sessionTitleFromMeta(meta schema.SessionMeta) string {
	if title := strings.TrimSpace(meta.Name); title != "" {
		return title
	}
	if prompt := compactSessionPromptTitle(meta.OriginalPrompt); prompt != "" {
		return prompt
	}
	return hubcore.ShortID(meta.ID)
}

func compactSessionPromptTitle(prompt string) string {
	prompt = strings.TrimSpace(strings.ReplaceAll(prompt, "\r", ""))
	if prompt == "" {
		return ""
	}
	if idx := strings.IndexByte(prompt, '\n'); idx >= 0 {
		prompt = strings.TrimSpace(prompt[:idx])
	}
	const maxLen = 80
	if len(prompt) <= maxLen {
		return prompt
	}
	return strings.TrimSpace(strings.ToValidUTF8(prompt[:maxLen-1], "")) + "…"
}

func pastSearchResult(e hubcore.PastEntry, decisions map[hubcore.ArchiveKey]bool, now time.Time) appwire.SearchResult {
	row := e.Row()
	return appwire.SearchResult{
		ID:       row.ID,
		Title:    searchPastTitle(e),
		State:    "ended",
		Project:  filepath.Base(row.WorkingDir),
		Age:      hubcore.AgeString(row.UpdatedAt),
		Ref:      row.Ref().String(),
		Archived: pastArchived(e, decisions, now),
	}
}

// pastArchived is a past entry's archived flag, the one pastSearchResult and
// the Past group's scope filter share so a fetch can admit by scope without
// building the whole result.
func pastArchived(e hubcore.PastEntry, decisions map[hubcore.ArchiveKey]bool, now time.Time) bool {
	// A past entry's state directory is named by its project's ID, but only
	// when that basename is well formed: the navigation tree skips a
	// malformed one, so search skips the project decision too rather than
	// applying one the tree would not (#2775).
	projectID, _ := stateDirProjectID(e.StateDir)
	row := e.Row()
	return hubcore.SessionArchived(decisions, hubcore.SessionDecisionID(decisions, row.ID, row.Ref().String()), projectID, "", hubcore.OrderUpdatedAt(row.UpdatedAt, row.CreatedAt), now)
}

// searchRoster is the live roster's view of session lineage, the data
// searchTopLevelFor resolves grouped subagents' anchors from: which sessions
// are live and the result built for each, which are running children, and
// the live session each child was reported by.
type searchRoster struct {
	isLive         map[string]bool
	liveResultByID map[string]appwire.SearchResult
	running        map[string]bool
	parentOf       map[string]string
}

// searchTopLevelFor resolves the top-level session a matching subagent groups
// under, as the wire's SearchTopLevel anchor data. The lineage walk is
// RootIndex.WalkToTopLevel, the one implementation the tree's rollup shares,
// so the walk's own rules — chain, cycle guard, fork supersession — cannot
// drift between the rail and search; the caller-owned rules are search's own,
// stated here: a subagent's parent is its meta's link, else the roster's
// report — the only link a live child has before its meta reaches the
// index, the same fallback the tree's rollup walk applies; a
// roster-reported running child is a subagent, meta or no, so the walk
// passes through a live delegate to the session it runs under instead of
// anchoring the group to a session with no row of its own; and a known
// ancestor is either indexed or live on the roster — so a roster-only
// ancestor resolves here where the tree's meta-only known check would not.
// The anchor's data is the ancestor's own search result — live from the row
// the Live group already built, ended from the past index otherwise — so a
// client renders the anchor exactly as that session's row.
func searchTopLevelFor(cfg hubcore.WebConfig, roots *hubcore.RootIndex, roster searchRoster, id string, decisions map[hubcore.ArchiveKey]bool, now time.Time) (*appwire.SearchTopLevel, bool) {
	// Lookup, not Find: the walk is asked about ids it will never resolve —
	// an orphan's missing parent, on every debounced query — and Find's
	// cache-miss path disk-probes, while Lookup is a pure map read of what
	// the index already folded in.
	lookup := func(id string) (hubcore.PastEntry, bool) {
		if cfg.Past == nil {
			return hubcore.PastEntry{}, false
		}
		return cfg.Past.Lookup(id)
	}
	parentOf := func(aid string) string {
		if pe, ok := lookup(aid); ok {
			row := pe.Row()
			if row.IsSubagent && row.ParentSessionID != "" {
				return row.ParentSessionID
			}
		}
		return roster.parentOf[aid]
	}
	// A live child the roster reports is a subagent here even without a
	// meta, so the walk continues through it rather than stopping at a
	// session the Live group excludes as a row-less running child.
	isSubagent := func(aid string) bool {
		return roots.IsSubagent(aid) || roster.running[aid]
	}
	known := func(aid string) bool {
		if _, ok := lookup(aid); ok {
			return true
		}
		return roster.isLive[aid]
	}
	walk, ok := roots.WalkToTopLevel(id, parentOf, isSubagent, known)
	if !ok {
		return nil, false
	}
	result, ok := roster.liveResultByID[walk.Top]
	if !ok {
		pe, indexed := lookup(walk.Top)
		if !indexed {
			return nil, false
		}
		result = pastSearchResult(pe, decisions, now)
	}
	return topLevelFromResult(result), true
}

// topLevelFromResult projects a session's own search result onto the anchor
// shape a grouped hit carries.
func topLevelFromResult(result appwire.SearchResult) *appwire.SearchTopLevel {
	return &appwire.SearchTopLevel{
		ID:              result.ID,
		Ref:             result.Ref,
		Title:           result.Title,
		Project:         result.Project,
		State:           result.State,
		Age:             result.Age,
		AskPending:      result.AskPending,
		AwaitingAnswer:  result.AwaitingAnswer,
		ApprovalPending: result.ApprovalPending,
	}
}

// searchInSessions is the In sessions group (S14): the sessions whose messages
// match query and scope admits, live ones first in the Live order, then ended
// ones newest first, at most searchInSessionsLimit, each with its newest hits
// and their snippets. Without a message index there is no group.
func searchInSessions(ctx context.Context, cfg hubcore.WebConfig, query, scope string, live []appwire.SearchResult, decisions map[hubcore.ArchiveKey]bool, now time.Time, admitSessionKind func(string) bool, admitPast func(hubcore.PastRow) bool) ([]appwire.SearchResult, error) {
	if cfg.MessageSearch == nil {
		return nil, nil
	}
	matches, err := cfg.MessageSearch.Match(ctx, query, searchHitsPerSession)
	if err != nil || len(matches) == 0 {
		return nil, err
	}
	var chosen []appwire.SearchResult
	seen := map[string]bool{}
	take := func(result appwire.SearchResult, isLive bool) {
		if admitSessionKind(result.ID) && searchScopeAdmits(scope, result.Archived, isLive) {
			result.HitCount = matches[result.ID].Count
			chosen = append(chosen, result)
		}
	}
	for _, result := range live {
		if len(chosen) == searchInSessionsLimit {
			break
		}
		if _, ok := matches[result.ID]; !ok {
			continue
		}
		seen[result.ID] = true
		take(result, true)
	}
	if cfg.Past != nil {
		for _, e := range cfg.Past.All() {
			if len(chosen) == searchInSessionsLimit {
				break
			}
			row := e.Row()
			if _, ok := matches[row.ID]; !ok || seen[row.ID] || !admitPast(row) {
				continue
			}
			take(pastSearchResult(e, decisions, now), false)
		}
	}
	var hits []hubcore.MessageHit
	for _, result := range chosen {
		hits = append(hits, matches[result.ID].Hits...)
	}
	texts, err := cfg.MessageSearch.Texts(ctx, hits)
	if err != nil {
		return nil, err
	}
	tokens := hubcore.SearchTokens(query)
	phrase := hubcore.SearchPhrase(query)
	next := 0
	for i := range chosen {
		for _, hit := range matches[chosen[i].ID].Hits {
			chosen[i].Hits = append(chosen[i].Hits, appwire.SearchHit{
				TranscriptKey: hit.TranscriptKey,
				Position:      hit.Position,
				Snippet:       searchSnippet(texts[next], tokens, phrase),
			})
			next++
		}
	}
	return chosen, nil
}

func sortLiveForSearch(live []hubcore.LiveEntry, past *hubcore.PastIndex) {
	slices.SortStableFunc(live, func(a, b hubcore.LiveEntry) int {
		return hubcore.LiveEntryWithPastCompare(a, b, past)
	})
}

func searchPastTitle(pe hubcore.PastEntry) string {
	row := pe.Row()
	if title := strings.TrimSpace(row.Name); title != "" {
		return title
	}
	return hubcore.ShortID(row.ID)
}
