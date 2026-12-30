package transcriptsearch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/filecheck"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// findLimitDefault and findLimitMax bound the number of matches returned. Spec
// §Input Schema: limit defaults to 10, hard max 50.
const (
	findLimitDefault = 10
	findLimitMax     = 50
)

// maxContentScan bounds the cross-session content scan: at most this many
// candidate transcripts are opened and substring-scanned per call. The scan is
// deliberately NOT unbounded — a project can accumulate thousands of sessions,
// and opening every transcript on a content query would make discovery O(corpus)
// and slow. When the scan stops before exhausting candidates, the response sets
// scan_truncated=true so the model knows coverage was partial (spec §"Discovery
// Cost"). 200 newest sessions is a generous triage window while keeping the worst
// case bounded.
const maxContentScan = 200

// snippetWidth is the approximate character width of a match excerpt.
const snippetWidth = 200

const (
	scopeCurrentProject = "current_project"
	scopeAllProjects    = "all_projects"
)

const (
	KindRoot     = "root"
	KindSubagent = "subagent"
	KindFork     = "fork"
)

// Snippet is one match excerpt: the seq it is addressable by, the role of the
// matching turn, and a bounded text excerpt. Shared by both response modes.
type Snippet struct {
	Seq     int    `json:"seq"`
	Role    string `json:"role"`
	Snippet string `json:"snippet"`
}

// snippetCollector accumulates snippets while collapsing pointers that resolve to
// the same seq. A TOOL_RESULTS turn is remapped to its owning ASSISTANT seq, so
// if both that ASSISTANT turn and its folded result match, they would otherwise
// burn two pointers on one addressable seq. Entries arrive seq-ascending and the
// owning ASSISTANT precedes its result, so first-seen-wins keeps the ASSISTANT
// turn's own role label — the most informative label for the heading the seq
// actually addresses.
type snippetCollector struct {
	out  []Snippet
	seen map[int]struct{}
}

func newSnippetCollector(capHint int) *snippetCollector {
	return &snippetCollector{out: make([]Snippet, 0, capHint), seen: make(map[int]struct{})}
}

// add records s unless a pointer for its seq was already collected; it reports
// whether the Snippet was newly added.
func (c *snippetCollector) add(s Snippet) bool {
	if _, dup := c.seen[s.Seq]; dup {
		return false
	}
	c.seen[s.Seq] = struct{}{}
	c.out = append(c.out, s)
	return true
}

// SessionRecord is one find_session_transcripts match. Field order follows
// spec §"Response". Only the fields explicitly listed in the spec are included;
// session_id, model, profile_id, created_at, has_transcript, and default_read
// are intentionally absent. When TranscriptRef is empty (legacy-named bucket
// whose name the ref grammar rejects), the session is still addressable by
// its bare session ID via read_transcript; the text format surfaces the ID
// so the model knows how to read it without a proj: ref.
type SessionRecord struct {
	TranscriptRef string    `json:"transcript_ref,omitempty"`
	Kind          string    `json:"kind"`
	Title         string    `json:"title"`
	UpdatedAt     time.Time `json:"updated_at"`
	ApproxTurns   int       `json:"approx_turns"`
	ParentRef     string    `json:"parent_ref,omitempty"`
	Project       string    `json:"project,omitempty"`
	IsCurrent     bool      `json:"is_current,omitempty"`
	Snippets      []Snippet `json:"snippets,omitempty"`
	// SessionID is not part of the JSON wire format (intentionally absent per
	// spec) but is carried for the text-format renderer so it can tell the
	// model how to address a legacy-bucket session that has no transcript_ref.
	SessionID string `json:"-"`
}

// Envelope is the find_session_transcripts response. Scanned and
// ScanTruncated are only meaningful when a content scan ran (i.e. query was
// present); they are omitted in catalog (no-query) and children_of mode.
type Envelope struct {
	Matches       []SessionRecord `json:"matches"`
	ScopeApplied  string          `json:"scope_applied"`
	Scanned       *int            `json:"scanned,omitempty"`
	ScanTruncated *bool           `json:"scan_truncated,omitempty"`
}

// Request is one find_session_transcripts call. ChildrenOf takes precedence
// over Query; an empty Scope means scopeCurrentProject; Limit is clamped to
// [1, findLimitMax] and zero or less means findLimitDefault.
type Request struct {
	Query      string
	ChildrenOf string
	Scope      string
	Limit      int
	Filters    Filters
}

// Filters narrows candidates by stored metadata before any transcript is
// opened. A zero value applies no filter.
type Filters struct {
	// Kind is "", KindRoot, KindSubagent or KindFork.
	Kind          string
	HasChildren   *bool
	MinTurns      *int
	MaxTurns      *int
	UpdatedAfter  *time.Time
	UpdatedBefore *time.Time
}

// Find answers one search request over the transcripts stored under stateDir.
// currentSessionID is the live session and currentMeta supplies its in-memory
// metadata, because the live session's on-disk metadata is stale mid-run; it
// may be nil when no live metadata exists.
func Find(ctx context.Context, stateDir, currentSessionID string, currentMeta func() schema.SessionMeta, req Request) (Envelope, error) {
	limit := clampFindLimit(req.Limit)
	if req.ChildrenOf != "" {
		return findChildren(stateDir, currentSessionID, currentMeta, req.ChildrenOf, limit, req.Filters)
	}
	scope := req.Scope
	if scope == "" {
		scope = scopeCurrentProject
	}
	return findAcrossSessions(ctx, stateDir, currentSessionID, currentMeta, req.Query, scope, limit, req.Filters)
}

// FormatFindings renders the find result as plain text: one numbered block
// per matching session — the transcript_ref handle, title, and metadata, with any
// matched snippets indented beneath — and a footer reporting the scope and (when a
// content scan ran) how many sessions were scanned. The structured Envelope is
// what Find returns; this is the text the model sees.
func FormatFindings(env Envelope) string {
	if len(env.Matches) == 0 {
		return fmt.Sprintf("No matching sessions (scope: %s).", env.ScopeApplied)
	}
	var b strings.Builder
	for i, m := range env.Matches {
		if m.TranscriptRef != "" {
			fmt.Fprintf(&b, "%d. %s — %s\n", i+1, m.TranscriptRef, m.Title)
		} else {
			// No transcript_ref: the session lives in a legacy-named
			// bucket whose name the ref grammar rejects. It is still
			// addressable by its bare session ID — surface it so the
			// model can pass it to read_transcript.
			fmt.Fprintf(&b, "%d. (no ref, bare id: %s) — %s\n", i+1, m.SessionID, m.Title)
		}
		meta := fmt.Sprintf("   %s · ~%d turns · updated %s", m.Kind, m.ApproxTurns, m.UpdatedAt.Format("2006-01-02 15:04"))
		if m.Project != "" {
			meta += " · project " + m.Project
		}
		if m.IsCurrent {
			meta += " · current"
		}
		b.WriteString(meta)
		b.WriteString("\n")
		if m.ParentRef != "" {
			fmt.Fprintf(&b, "   parent: %s\n", m.ParentRef)
		}
		for _, s := range m.Snippets {
			fmt.Fprintf(&b, "   seq %d (%s): %s\n", s.Seq, s.Role, s.Snippet)
		}
	}
	footer := fmt.Sprintf("\n%d match", len(env.Matches))
	if len(env.Matches) != 1 {
		footer += "es"
	}
	footer += " (scope: " + env.ScopeApplied
	if env.Scanned != nil {
		footer += fmt.Sprintf(", scanned %d", *env.Scanned)
		if env.ScanTruncated != nil && *env.ScanTruncated {
			footer += ", scan truncated"
		}
	}
	footer += ")"
	b.WriteString(footer)
	return b.String()
}

// filterCandidates applies the metadata-only filters before any transcript is
// opened. has_children is computed over the whole candidate set: a candidate is
// a parent when some other candidate names it as its ParentSessionID.
func filterCandidates(candidates []findCandidate, f Filters, currentID string, currentMeta func() schema.SessionMeta) []findCandidate {
	if f.Kind == "" && f.HasChildren == nil && f.MinTurns == nil && f.MaxTurns == nil &&
		f.UpdatedAfter == nil && f.UpdatedBefore == nil {
		return candidates
	}
	// The parent set is only needed to answer has_children, so build it only
	// when that filter is set.
	var parents map[string]struct{}
	if f.HasChildren != nil {
		parents = make(map[string]struct{}, len(candidates))
		for _, c := range candidates {
			if c.meta.ParentSessionID != "" {
				parents[c.meta.ParentSessionID] = struct{}{}
			}
		}
	}
	out := candidates[:0:0]
	for _, c := range candidates {
		if f.Kind != "" && sessionKind(c.meta) != f.Kind {
			continue
		}
		if f.HasChildren != nil {
			_, has := parents[c.meta.ID]
			if has != *f.HasChildren {
				continue
			}
		}
		turns, updated := candidateFreshness(c, currentID, currentMeta)
		if f.MinTurns != nil && turns < *f.MinTurns {
			continue
		}
		if f.MaxTurns != nil && turns > *f.MaxTurns {
			continue
		}
		if f.UpdatedAfter != nil && updated.Before(*f.UpdatedAfter) {
			continue
		}
		if f.UpdatedBefore != nil && updated.After(*f.UpdatedBefore) {
			continue
		}
		out = append(out, c)
	}
	return out
}

// clampFindLimit applies the default (10) and hard max (50) to the caller-supplied
// limit. A zero or negative limit becomes the default.
func clampFindLimit(n int) int {
	if n <= 0 {
		return findLimitDefault
	}
	if n > findLimitMax {
		return findLimitMax
	}
	return n
}

// buildSessionRecord assembles the wire record for a candidate. ParentRef is
// encoded relative to the current bucket (the ref the model can pass back).
// currentID is the live session's ID; a match sets IsCurrent. The match
// requires BOTH the current bucket (c.projectID == "", i.e. the candidate is
// in the current state dir) AND the ID — a duplicate ID in a sibling bucket must
// not get IsCurrent or the live overlay. currentMeta (when non-nil) supplies the
// live session's in-memory meta: the current session's on-disk meta is stale
// mid-run (its turn count and updated-at are only flushed at turn boundaries),
// so those freshness fields are overlaid from memory.
func buildSessionRecord(c findCandidate, snips []Snippet, currentID string, currentMeta func() schema.SessionMeta, resolver ...*projectNameResolver) SessionRecord {
	turnCount, updatedAt := candidateFreshness(c, currentID, currentMeta)
	parentRef := ""
	if c.meta.ParentSessionID != "" {
		parentRef = bucketref.RefFor(c.projectID, c.meta.ParentSessionID)
	}
	pName := ""
	if len(resolver) > 0 && resolver[0] != nil {
		pName = resolver[0].projectName(c.meta, c.bucketDir)
	} else {
		pName = projectName(c.meta, c.bucketDir)
	}
	return SessionRecord{
		TranscriptRef: bucketref.RefFor(c.projectID, c.meta.ID),
		Kind:          sessionKind(c.meta),
		Title:         runetrim.FirstLineClamp(schema.SessionDisplayName(c.meta), 120),
		UpdatedAt:     updatedAt,
		ApproxTurns:   turnCount,
		ParentRef:     parentRef,
		Project:       pName,
		IsCurrent:     c.projectID == "" && c.meta.ID == currentID,
		Snippets:      snips,
		SessionID:     c.meta.ID,
	}
}

// candidateFreshness resolves a candidate's effective turn count and updated-at
// time. The current session's on-disk meta is stale mid-run (its turn count and
// updated-at are only flushed at turn boundaries), so when currentMeta is
// non-nil and the candidate is the live session those freshness fields are
// overlaid from memory. Both buildSessionRecord and the metadata filters use
// this, so a filtered field and a reported field always agree.
func candidateFreshness(c findCandidate, currentID string, currentMeta func() schema.SessionMeta) (int, time.Time) {
	if currentMeta != nil && c.projectID == "" && c.meta.ID == currentID {
		live := currentMeta()
		return live.TurnCount, live.UpdatedAt
	}
	return c.meta.TurnCount, c.meta.UpdatedAt
}

// sortCandidatesNewestFirst sorts candidates by UpdatedAt descending, ID ascending as
// a stable tie-break, with the current session always last. The current session
// is identified by BOTH the current bucket (projectID == "") AND the ID — a
// duplicate ID in a sibling bucket is not the current session.
func sortCandidatesNewestFirst(candidates []findCandidate, currentID string) {
	slices.SortFunc(candidates, func(a, b findCandidate) int {
		aIsCurrent := a.projectID == "" && a.meta.ID == currentID
		bIsCurrent := b.projectID == "" && b.meta.ID == currentID
		if aIsCurrent != bIsCurrent {
			if aIsCurrent {
				return 1 // current session sorts after non-current
			}
			return -1
		}
		if c := b.meta.UpdatedAt.Compare(a.meta.UpdatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.meta.ID, b.meta.ID)
	})
}

// recordsUpTo builds sessionRecords for the first limit already-sorted candidates
// that have a readable transcript on disk. bucketMetas, when supplied, is the
// metadata discovery already read, which the project-name resolver reuses.
func recordsUpTo(candidates []findCandidate, snipsFor func(c findCandidate) []Snippet, currentID string, limit int, currentMeta func() schema.SessionMeta, bucketMetas ...map[string][]schema.SessionMeta) []SessionRecord {
	resolver := newProjectNameResolver(bucketMetas...)
	var out []SessionRecord
	for _, c := range candidates {
		if len(out) >= limit {
			break
		}
		if !transcriptExists(c.bucketDir, c.meta.ID) {
			continue
		}
		out = append(out, buildSessionRecord(c, snipsFor(c), currentID, currentMeta, resolver))
	}
	return out
}

// findAcrossSessions implements catalog (no query) and content-search (query
// present) over all buckets in scope. With no query: metadata-only, newest-first,
// current last, no scan metrics. With a query: metadata match first (cheap, no
// file open); on miss, bounded raw content scan tracking scanned/scanTruncated.
func findAcrossSessions(ctx context.Context, stateDir, currentSessionID string, currentMeta func() schema.SessionMeta, query, scope string, limit int, filters Filters) (Envelope, error) {
	buckets, scopeApplied, err := findBuckets(stateDir, scope)
	if err != nil {
		return Envelope{}, err
	}
	currentID := currentSessionID

	candidates, bucketMetas := collectCandidates(buckets, stateDir)
	// Metadata-only filters run before any transcript is opened, so a filtered
	// candidate never consumes the content-scan budget.
	candidates = filterCandidates(candidates, filters, currentID, currentMeta)
	sortCandidatesNewestFirst(candidates, currentID)

	var records []SessionRecord
	var scanned *int
	var scanTruncated *bool

	if query == "" {
		// Catalog: metadata-only, no scan.
		records = recordsUpTo(candidates, func(_ findCandidate) []Snippet { return nil }, currentID, limit, currentMeta, bucketMetas)
	} else {
		// Content-search: track coverage.
		resolver := newProjectNameResolver(bucketMetas)
		n := 0
		trunc := false
		needle := strings.ToLower(query)
		for _, c := range candidates {
			if err := ctx.Err(); err != nil {
				return Envelope{}, err
			}
			if len(records) >= limit {
				break
			}
			if !transcriptExists(c.bucketDir, c.meta.ID) {
				continue
			}
			if snips, matched := matchCandidate(ctx, c, query, needle, &n, &trunc); matched {
				records = append(records, buildSessionRecord(c, snips, currentID, currentMeta, resolver))
			}
		}
		// A cancellation inside the last candidate's read is swallowed as a
		// non-match, so the partial result must not be returned as complete.
		if err := ctx.Err(); err != nil {
			return Envelope{}, err
		}
		scanned = &n
		scanTruncated = &trunc
	}

	return Envelope{
		Matches:       records,
		ScopeApplied:  scopeApplied,
		Scanned:       scanned,
		ScanTruncated: scanTruncated,
	}, nil
}

// findChildren resolves the parent ref (metadata only — no transcript open),
// then lists all candidates in the parent's bucket and returns those whose
// ParentSessionID matches the parent. The metadata filters apply here too, over
// the whole bucket so a has_children filter still sees the parent relation.
func findChildren(stateDir, currentSessionID string, currentMeta func() schema.SessionMeta, ref string, limit int, filters Filters) (Envelope, error) {
	bucketDir, parentID, scopeApplied, err := parentBucketAndID(ref, stateDir, currentSessionID)
	if err != nil {
		return Envelope{}, err
	}
	currentID := currentSessionID

	candidates, bucketMetas := collectCandidates([]string{bucketDir}, stateDir)
	candidates = filterCandidates(candidates, filters, currentID, currentMeta)

	// Keep only direct children of parentID.
	var children []findCandidate
	for _, c := range candidates {
		if c.meta.ParentSessionID == parentID {
			children = append(children, c)
		}
	}

	sortCandidatesNewestFirst(children, currentID)

	// parentBucketAndID may stat candidate buckets to locate the parent for a
	// bare ID, but it opens no transcript. Every returned child must still be a
	// read-able ref, so children are gated on the same transcriptExists (os.Stat,
	// not a body open) as the catalog: a spawned child whose transcript was never
	// flushed is not auditable and is excluded.
	records := recordsUpTo(children, func(findCandidate) []Snippet { return nil }, currentID, limit, currentMeta, bucketMetas)

	return Envelope{
		Matches:      records,
		ScopeApplied: scopeApplied,
	}, nil
}

// findBuckets returns the bucket dirs to scan for the requested scope and the
// scope actually applied. current_project is just the current bucket.
// all_projects enumerates sibling buckets via userdirs.StateHomeForBucketDir → enumerateBuckets;
// under a flat state dir (userdirs.StateHomeForBucketDir == "") it degrades to the current bucket
// and reports current_project (spec §"Discovery Cost").
func findBuckets(currentStateDir, scope string) (buckets []string, scopeApplied string, err error) {
	return findBucketsWithEnumerate(currentStateDir, scope, enumerateBuckets)
}

func findBucketsWithEnumerate(currentStateDir, scope string, enumerate func(string) ([]string, error)) (buckets []string, scopeApplied string, err error) {
	if scope != scopeAllProjects {
		// Validate the layout prefix for the current bucket on every scope,
		// not just all_projects. The all_projects path gets prefix validation
		// via enumerateBuckets (which returns errSymlinkedLayoutPrefix); the
		// current-bucket fast path previously returned the bucket unvalidated,
		// so find reported "No matching sessions" while read_transcript and
		// all_projects surfaced the explicit symlink refusal. Propagate the
		// refusal so all three paths agree (finding 5).
		if err := ValidateLayoutPrefix(currentStateDir); err != nil {
			return nil, "", err
		}
		return []string{currentStateDir}, scopeCurrentProject, nil
	}
	sh := userdirs.StateHomeForBucketDir(currentStateDir)
	if sh == "" {
		// Validate the layout prefix for the current bucket on the flat
		// all_projects path too. ValidateLayoutPrefix Lstats the bucket
		// dir itself (SymlinkErrorDeep rooted at the bucket does not), so
		// a symlinked flat --state-dir is refused here rather than
		// silently returning the bucket — which find would then report as
		// "No matching sessions" while read_transcript surfaces the refusal.
		if err := ValidateLayoutPrefix(currentStateDir); err != nil {
			return nil, "", err
		}
		return []string{currentStateDir}, scopeCurrentProject, nil
	}
	all, enumerateErr := enumerate(sh)
	if enumerateErr != nil {
		if errors.Is(enumerateErr, errSymlinkedLayoutPrefix) {
			return nil, "", enumerateErr
		}
		// Other errors (e.g. bad glob pattern): fall back to current project.
		return []string{currentStateDir}, scopeCurrentProject, nil
	}
	if len(all) == 0 {
		return []string{currentStateDir}, scopeCurrentProject, nil
	}
	return all, scopeAllProjects, nil
}

// findCandidate pairs a session meta with the bucket it lives in, so its ref can
// be encoded relative to the current bucket and its transcript located.
type findCandidate struct {
	meta      schema.SessionMeta
	bucketDir string
	projectID string // "" when this is the current bucket (→ local: ref)
}

// collectCandidates lists SessionMetas (cheap, meta-only) over each bucket and
// pairs each with its bucket. The projectID is "" for the bucket that IS the
// current state dir (so its refs are local:), and the bucket's project ID for
// every sibling (proj: refs). The current bucket is identified by absolute-path
// equality, not list position, because enumerateBuckets returns buckets in
// arbitrary glob order.
//
// bucketMetas is the metadata as read, keyed by bucket. It is returned rather
// than discarded because the project-name resolver needs exactly this data to
// infer a label from siblings: handing it over keeps a search from decoding the
// same bucket once per labelled row.
func collectCandidates(buckets []string, currentStateDir string) ([]findCandidate, map[string][]schema.SessionMeta) {
	currentAbs, _ := filepath.Abs(currentStateDir)
	// Validate the layout prefix for the current bucket: it enters this
	// function directly (not via enumerateBuckets, which already validates
	// the prefix for sibling buckets). SymlinkErrorDeep below is rooted at
	// the bucket, so ancestors above it (evener/, evener/projects/) are not
	// checked. A symlinked evener/ within the state root would let metas
	// from outside the state root surface in find + children_of results.
	currentPrefixOK := ValidateLayoutPrefix(currentStateDir) == nil
	var out []findCandidate
	bucketMetas := make(map[string][]schema.SessionMeta)
	for _, bucket := range buckets {
		bucketAbs, _ := filepath.Abs(bucket)
		if bucketAbs == currentAbs && !currentPrefixOK {
			continue
		}
		// Skip buckets whose sessions/ dir is a symlink pointing outside
		// the state root: ListSessionMetas uses afero.ReadDir which follows
		// symlinked directories, so metas from outside the state root would
		// surface in find + children_of results while read_transcript
		// rejects them.
		sessDir := schema.SessionsDir(bucket)
		if err := filecheck.SymlinkErrorDeep(sessDir, bucket); err != nil {
			continue
		}
		metas, err := schema.ListSessionMetas(bucket)
		if err != nil {
			continue
		}
		bucketMetas[bucket] = metas
		projectID := ""
		if bucketAbs, _ := filepath.Abs(bucket); bucketAbs != currentAbs {
			projectID = filepath.Base(bucket)
		}
		for _, m := range metas {
			if identifier.ValidateSessionID(m.ID) != nil {
				continue
			}
			out = append(out, findCandidate{meta: m, bucketDir: bucket, projectID: projectID})
		}
	}
	return out, bucketMetas
}

// matchCandidate decides whether a candidate matches the query and, if it matched
// on content, returns the rendered snippets. Metadata is checked first (cheap,
// no file open). Only on a metadata miss is the transcript opened for a bounded
// content scan; scanned/scanTruncated track that coverage. scanned counts only
// transcripts actually OPENED — a metadata-miss candidate whose transcript file
// is absent does not consume the budget.
func matchCandidate(ctx context.Context, c findCandidate, query, needle string, scanned *int, scanTruncated *bool) ([]Snippet, bool) {
	if metaMatches(c.meta, needle) {
		return metadataSnippets(c.meta, query, needle), true
	}
	// Content scan is bounded: once maxContentScan transcripts have been opened,
	// stop scanning further candidates and flag the partial coverage.
	if *scanned >= maxContentScan {
		*scanTruncated = true
		return nil, false
	}
	snips, opened := contentSnippets(ctx, c.bucketDir, c.meta.ID, query, needle)
	if opened {
		*scanned++
	}
	if len(snips) == 0 {
		return nil, false
	}
	return snips, true
}

// metadataSnippetSeq marks a metadata-only Snippet's seq as not a turn address.
// The metadata-only fast path deliberately opens no transcript, and a subagent
// or fork can carry inherited context ahead of its own assignment, so the
// matching text need not live at turn 0 — a metadata Snippet cannot name a real
// turn. The sentinel is negative so no caller can mistake it for one.
const metadataSnippetSeq = -1

// metadataSnippets renders a bounded evidence Snippet for a metadata-only match
// so the record is not context-free. The initial prompt is the strongest
// evidence (it is what the user asked); the title is the fallback. A match on
// another metadata field (id, model, parent, working dir) yields no Snippet.
// The seq is metadataSnippetSeq, not a turn address.
func metadataSnippets(m schema.SessionMeta, query, needle string) []Snippet {
	if m.OriginalPrompt != "" && strings.Contains(strings.ToLower(m.OriginalPrompt), needle) {
		return []Snippet{{Seq: metadataSnippetSeq, Role: "user", Snippet: makeSnippet(m.OriginalPrompt, query, snippetWidth)}}
	}
	// Only the generated name, not SessionDisplayName: that falls back to the
	// prompt (handled above) and then the session ID, and an ID match should not
	// be mislabelled as a title.
	if title := strings.TrimSpace(m.Name); title != "" && strings.Contains(strings.ToLower(title), needle) {
		return []Snippet{{Seq: metadataSnippetSeq, Role: "title", Snippet: makeSnippet(title, query, snippetWidth)}}
	}
	return nil
}

// metaMatches reports whether the cheap SessionMeta fields contain the needle
// (already lowercased). Covers session ID, title, original prompt, model,
// profile ID, parent session ID, and recorded working directory.
func metaMatches(m schema.SessionMeta, needle string) bool {
	fields := []string{
		m.ID,
		schema.SessionDisplayName(m),
		m.OriginalPrompt,
		m.Model,
		m.ProfileID,
		m.ParentSessionID,
		m.EnvInfo.WorkingDir,
	}
	for _, f := range fields {
		if f != "" && strings.Contains(strings.ToLower(f), needle) {
			return true
		}
	}
	return false
}

// contentSnippets does the cheap raw substring scan of one transcript's raw entry
// text and renders snippets for the matching turns. It opens and parses the
// transcript only when reached; the second return reports whether the file was
// actually opened, so the caller counts only real opens toward the scan budget.
func contentSnippets(ctx context.Context, bucketDir, sessionID, query, needle string) (snips []Snippet, opened bool) {
	// Validate the layout prefix for in-layout buckets: SymlinkErrorDeep
	// below is rooted at bucketDir, so ancestors above it are not checked.
	// For sibling buckets from enumerateBuckets, the prefix was already
	// validated; for the current bucket, this is the first check.
	if err := ValidateLayoutPrefix(bucketDir); err != nil {
		return nil, false
	}
	path := schema.SessionTranscriptPath(bucketDir, sessionID)
	// Reject symlinked transcript files (and symlinked sessions/ dirs) before
	// reading — a symlink could point outside the state root.
	if err := filecheck.SymlinkErrorDeep(path, bucketDir); err != nil {
		return nil, false
	}
	_, entries, _, err := transcriptview.ReadTranscript(ctx, path, bucketDir)
	if err != nil {
		return nil, false
	}
	entries = transcriptview.PublicTranscriptEntries(entries)
	collector := newSnippetCollector(0)
	for i := range entries {
		text := rawEntryText(entries[i].Turn)
		if text == "" || !strings.Contains(strings.ToLower(text), needle) {
			continue
		}
		seq := i
		if entries[i].Turn.Kind == schema.TurnToolResults {
			if owner, ok := transcriptview.OwningAssistantSeq(entries, i); ok {
				seq = owner
			}
		}
		collector.add(Snippet{
			Seq:     seq,
			Role:    turnRoleLabel(entries[i].Turn.Kind),
			Snippet: makeSnippet(text, query, snippetWidth),
		})
	}
	// Rank within the session: the matching user message is the evidence a
	// reader wants first, then the assistant, then tool output; sequence is the
	// stable tie-break within a rank.
	out := collector.out
	slices.SortStableFunc(out, func(a, b Snippet) int {
		if c := cmp.Compare(snippetRoleRank(a.Role), snippetRoleRank(b.Role)); c != 0 {
			return c
		}
		return cmp.Compare(a.Seq, b.Seq)
	})
	return out, true
}

// snippetRoleRank orders Snippet roles by evidence value: a matching user
// message, then the assistant, then tool output, then everything else.
func snippetRoleRank(role string) int {
	switch role {
	case "user":
		return 0
	case "assistant":
		return 1
	case "tool_result":
		return 2
	default:
		return 3
	}
}

// transcriptExists is a cheap stat of the transcript JSONL file (no parse).
// Delegates to existsNonSymlink so symlinked files, symlinked sessions/ dirs,
// symlinked bucket dirs, and non-regular entries (directories, FIFOs) are all
// rejected — find must not return refs read_transcript rejects.
func transcriptExists(bucketDir, sessionID string) bool {
	return existsNonSymlink(schema.SessionTranscriptPath(bucketDir, sessionID), bucketDir)
}

// sessionKind derives the session classification (not a stored field):
// subagent (IsSubagent) → fork (ParentSessionID set or DivergenceTurn>0, but not
// a subagent) → root otherwise.
func sessionKind(m schema.SessionMeta) string {
	if m.IsSubagent {
		return KindSubagent
	}
	if m.ParentSessionID != "" || m.DivergenceTurn > 0 {
		return KindFork
	}
	return KindRoot
}

// turnRoleLabel maps a turn kind to the lowercased role label used in snippets.
func turnRoleLabel(kind schema.TurnKind) string {
	switch kind {
	case schema.TurnUserInput:
		return "user"
	case schema.TurnAssistant:
		return "assistant"
	case schema.TurnToolResults, schema.TurnTool:
		return "tool_result"
	case schema.TurnSteering:
		return "steering"
	case schema.TurnSummary:
		return "summary"
	case schema.TurnCheckpoint:
		return "checkpoint"
	case schema.TurnSystem:
		return "system"
	default:
		return strings.ToLower(string(kind))
	}
}

// rawEntryText concatenates the FULL, un-summarized searchable text of a turn:
// assistant text, thinking, full tool-call arguments (NOT toolInputSummary), and
// full tool-result bodies. Used by the cross-session content scan so a query
// appearing only in a long command tail or a written file body IS found.
func rawEntryText(t schema.Turn) string {
	if !t.Kind.PublicTranscript() {
		return ""
	}
	var parts []string
	for i := range t.Message.Content {
		p := &t.Message.Content[i]
		switch p.Kind {
		case llm.ContentText:
			if p.Text != "" {
				parts = append(parts, p.Text)
			}
		case llm.ContentThinking:
			if p.Thinking != nil && p.Thinking.Text != "" {
				parts = append(parts, p.Thinking.Text)
			}
		case llm.ContentToolCall:
			if p.ToolCall != nil {
				parts = append(parts, p.ToolCall.Name, string(p.ToolCall.Arguments))
			}
		case llm.ContentToolResult:
			if p.ToolResult != nil {
				parts = append(parts, fmt.Sprint(p.ToolResult.Content))
			}
		}
	}
	return strings.Join(parts, "\n")
}

// makeSnippet returns a ~width-char excerpt of text centered on the first
// case-insensitive occurrence of query, with ellipses where the excerpt is
// clipped. Newlines are collapsed to spaces so the Snippet stays one line. When
// query is not found (only reachable via odd callers), the leading width chars
// are returned.
func makeSnippet(text, query string, width int) string {
	flat := strings.Join(strings.Fields(text), " ")
	lower := strings.ToLower(flat)
	idx := strings.Index(lower, strings.ToLower(query))
	if idx < 0 {
		return runetrim.TruncRunes(flat, width)
	}

	runes := []rune(flat)
	// Convert the byte index into a rune index for safe slicing. idx is a byte
	// offset into lower, which may differ in byte length from flat (ToLower can
	// re-encode a rune to a different byte count, e.g. an invalid byte → RuneError),
	// so count runes in lower's prefix — ToLower preserves rune count, so the rune
	// index is valid for flat's rune slice.
	matchRune := len([]rune(lower[:idx]))
	qLen := len([]rune(query))

	half := max((width-qLen)/2, 0)
	start := max(matchRune-half, 0)
	end := start + width
	if end > len(runes) {
		end = len(runes)
		start = max(end-width, 0)
	}

	excerpt := string(runes[start:end])
	if start > 0 {
		excerpt = "…" + excerpt
	}
	if end < len(runes) {
		excerpt += "…"
	}
	return excerpt
}
