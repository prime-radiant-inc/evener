//go:build linux || darwin

package hub

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	agentsandbox "primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
)

const (
	transcriptFamilyMaxMembers          = 256
	transcriptFamilyMaxDepth            = 64
	transcriptFamilyMaxBuckets          = 4096
	transcriptFamilyMaxProjectsEntries  = 4096
	transcriptFamilyMaxJournalRoots     = 1 << 16
	transcriptFamilyMaxJournalClaims    = 1 << 18
	transcriptFamilyMaxJournalIssues    = 1024
	transcriptFamilyMaxSessionMetaBytes = 8 << 20
)

// errTranscriptFamilyUncertain marks a refusal to return family members when
// durable evidence is missing, contradictory, malformed, torn or over-bound.
var errTranscriptFamilyUncertain = errors.New("transcript family membership is uncertain")

func uncertainTranscriptFamily(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errTranscriptFamilyUncertain, fmt.Sprintf(format, args...))
}

type transcriptFamilyKey struct {
	stateDir string
	id       string
}

// A pass can outlive many catalog generations. Keep only membership and
// reservation facts, so old conversation previews can leave memory.
type transcriptFamilyBinding struct {
	key                transcriptFamilyKey
	parent, root       string
	harness, workspace string
	revision           uint64
	updatedAt          time.Time
	subagent           bool
}

func cleanTranscriptFamilyStateDir(dir string) string {
	if dir == "" {
		return ""
	}
	return filepath.Clean(dir)
}

func newTranscriptFamilyKey(stateDir, id string) transcriptFamilyKey {
	return transcriptFamilyKey{stateDir: cleanTranscriptFamilyStateDir(stateDir), id: id}
}

type transcriptFamilyMetaResult struct {
	meta schema.SessionMeta
	err  error
}

type transcriptFamilyJournalResult struct {
	journal agent.DelegateFamilyJournal
	err     error
}

type transcriptFamilyLocationResult struct {
	err error
}

type transcriptFamilyClaimSet struct {
	first    transcriptFamilyKey
	second   transcriptFamilyKey
	overflow bool
}

func (s transcriptFamilyClaimSet) hasAny() bool {
	return s.first != (transcriptFamilyKey{}) || s.second != (transcriptFamilyKey{}) || s.overflow
}

func (s transcriptFamilyClaimSet) ownsExactly(root transcriptFamilyKey) bool {
	return !s.overflow && s.first == root && s.second == (transcriptFamilyKey{})
}

type transcriptFamilyJournalIssue struct {
	claims []string
}

type transcriptFamilyPreparedEvidence struct {
	claims          map[string]transcriptFamilyClaimSet
	issues          map[transcriptFamilyKey]transcriptFamilyJournalIssue
	issueClaimCount int
}

type transcriptFamilyPreparation struct {
	ready            bool
	entriesIndex     int
	queue            []transcriptFamilyKey
	unindexedRoots   map[transcriptFamilyKey]bool
	canonicalBuckets []string
	bucketIndex      int
	currentDir       *os.File
	currentBucket    string
	retryCursor      int
	failure          error
}

// transcriptFamilyLookup is one pass's bounded, reusable view over the
// installed catalog keys. prepare incrementally scans installed entry journals
// and hidden root session directories under canonical project buckets, keeping
// only reverse claim-owner/ambiguity identities and uncertain-journal issue
// identities. Callers advance prepare within their wake budget outside claims,
// use resolve for pre-claim candidates, and use revalidate for a fresh
// re-resolve under sorted exclusive family claims without rescanning the
// installation. refresh (or a new lookup) starts a new pass and closes any
// open scan handle.
type transcriptFamilyLookup struct {
	entries      []transcriptFamilyBinding
	byID         map[string]int // index in entries, or -1 for ambiguous or derived rows
	subagentRefs map[string][]transcriptFamilyKey
	buckets      []string
	locations    map[string]transcriptFamilyLocationResult
	metas        map[transcriptFamilyKey]transcriptFamilyMetaResult
	journals     map[transcriptFamilyKey]transcriptFamilyJournalResult
	evidence     *transcriptFamilyPreparedEvidence
	prep         *transcriptFamilyPreparation
	initErr      error
}

func newTranscriptFamilyLookup(entries []hubcore.PastEntry) *transcriptFamilyLookup {
	lookup := &transcriptFamilyLookup{}
	lookup.refresh(entries)
	return lookup
}

// refresh starts a new pass from entries, closing any directory handle left by
// an interrupted preparation. refresh(nil) is a complete teardown.
func (l *transcriptFamilyLookup) refresh(entries []hubcore.PastEntry) {
	l.close()
	l.entries = make([]transcriptFamilyBinding, len(entries))
	l.byID = make(map[string]int, len(entries))
	l.subagentRefs = make(map[string][]transcriptFamilyKey)
	l.buckets = nil
	l.initErr = nil
	l.evidence = &transcriptFamilyPreparedEvidence{
		claims: make(map[string]transcriptFamilyClaimSet),
		issues: make(map[transcriptFamilyKey]transcriptFamilyJournalIssue),
	}
	l.prep = &transcriptFamilyPreparation{unindexedRoots: make(map[transcriptFamilyKey]bool)}
	bucketSet := make(map[string]bool)
	for i, entry := range entries {
		row := entry.Row()
		key := newTranscriptFamilyKey(entry.StateDir, row.ID)
		if dir := key.stateDir; dir != "" {
			if !bucketSet[dir] {
				if len(bucketSet) >= transcriptFamilyMaxBuckets {
					l.setInitErr(uncertainTranscriptFamily("state bucket set exceeds %d buckets", transcriptFamilyMaxBuckets))
					break
				}
				bucketSet[dir] = true
			}
		}
		l.entries[i] = transcriptFamilyBinding{
			key: key, parent: row.ParentSessionID, root: row.JobTreeRootSessionID,
			harness: row.ACPHarness, workspace: row.WorkspaceRef, subagent: row.IsSubagent,
			revision: row.Revision, updatedAt: row.UpdatedAt,
		}
		if _, duplicate := l.byID[row.ID]; duplicate || entry.Derived() {
			l.byID[row.ID] = -1
		} else {
			l.byID[row.ID] = i
		}
		if !row.IsSubagent {
			continue
		}
		if parent := row.ParentSessionID; parent != "" {
			l.subagentRefs[parent] = append(l.subagentRefs[parent], key)
		}
		if root := row.JobTreeRootSessionID; root != "" && root != row.ParentSessionID {
			l.subagentRefs[root] = append(l.subagentRefs[root], key)
		}
	}
	if l.initErr == nil {
		projectsRoots := make(map[string]bool)
		for dir := range bucketSet {
			if projectsRoot, ok := transcriptFamilyCanonicalProjectsRoot(dir); ok {
				projectsRoots[projectsRoot] = true
			}
		}
		for projectsRoot := range projectsRoots {
			l.scanProjectBuckets(projectsRoot, bucketSet)
			if l.initErr != nil {
				break
			}
		}
	}
	l.buckets = make([]string, 0, len(bucketSet))
	for dir := range bucketSet {
		l.buckets = append(l.buckets, dir)
	}
	slices.Sort(l.buckets)
	l.prep.canonicalBuckets = make([]string, 0, len(l.buckets))
	for _, dir := range l.buckets {
		if _, ok := transcriptFamilyCanonicalProjectsRoot(dir); ok {
			l.prep.canonicalBuckets = append(l.prep.canonicalBuckets, dir)
		}
	}
}

func transcriptFamilyCanonicalProjectsRoot(stateDir string) (string, bool) {
	dir := cleanTranscriptFamilyStateDir(stateDir)
	if dir == "" {
		return "", false
	}
	projectsRoot := filepath.Dir(dir)
	if _, ok := stateDirProjectID(dir); filepath.Base(projectsRoot) != "projects" || !ok {
		return "", false
	}
	return projectsRoot, true
}

// openTranscriptFamilyDir opens path as a directory below anchor without
// following a symlink at anchor or any component beneath it, and without
// blocking on a FIFO. Symlinks above anchor (for example macOS /var) stay
// followable, matching execenv.OpenRegularBeneathRoot's anchor rule.
func openTranscriptFamilyDir(path, anchor string) (*os.File, error) {
	cleanPath := filepath.Clean(path)
	cleanAnchor := filepath.Clean(anchor)
	rel, err := filepath.Rel(cleanAnchor, cleanPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("directory %q is outside anchor %q", path, anchor)
	}
	parent := filepath.Dir(cleanAnchor)
	resolvedParent, ok := identifier.ResolveCleanOK(parent)
	if !ok {
		resolvedParent = parent
	}
	canonical := filepath.Join(resolvedParent, filepath.Base(cleanAnchor), rel)
	fd, err := agentsandbox.OpenNoSymlinks(canonical, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	dir := os.NewFile(uintptr(fd), path)
	if dir == nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("open directory %q: no file for descriptor", path)
	}
	return dir, nil
}

func transcriptFamilyRegularPresent(stateDir, path string) (bool, error) {
	file, err := execenv.OpenRegularBeneathRoot(path, stateDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if err := file.Close(); err != nil {
		return false, err
	}
	return true, nil
}

func transcriptFamilyLoadMeta(stateDir, id string) (schema.SessionMeta, error) {
	path := schema.SessionMetaPath(stateDir, id)
	file, err := execenv.OpenRegularBeneathRoot(path, stateDir)
	if err != nil {
		return schema.SessionMeta{}, err
	}
	data, readErr := identifier.ReadRegularDescriptor(file, transcriptFamilyMaxSessionMetaBytes)
	closeErr := file.Close()
	if readErr != nil {
		return schema.SessionMeta{}, readErr
	}
	if closeErr != nil {
		return schema.SessionMeta{}, closeErr
	}
	var meta schema.SessionMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return schema.SessionMeta{}, err
	}
	if meta.ID != id {
		return schema.SessionMeta{}, fmt.Errorf("session meta ID %q does not match requested session ID %q", meta.ID, id)
	}
	return meta, nil
}

// close releases any directory handle held by an interrupted preparation.
// Progress already made is retained; a later prepare reopens the current
// canonical bucket from its start.
func (l *transcriptFamilyLookup) close() {
	if l == nil || l.prep == nil || l.prep.currentDir == nil {
		return
	}
	_ = l.prep.currentDir.Close()
	l.prep.currentDir = nil
	l.prep.currentBucket = ""
}

func (l *transcriptFamilyLookup) setInitErr(err error) {
	if l.initErr == nil {
		l.initErr = err
	}
}

// scanProjectBuckets reads a projects directory in chunks so an unlimited
// collection of invalid sibling names cannot be read or sorted in one shot.
func (l *transcriptFamilyLookup) scanProjectBuckets(projectsRoot string, bucketSet map[string]bool) {
	dir, err := openTranscriptFamilyDir(projectsRoot, projectsRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		l.setInitErr(uncertainTranscriptFamily("open project buckets under %s: %v", projectsRoot, err))
		return
	}
	defer func() { _ = dir.Close() }()
	scanned := 0
	for {
		siblings, readErr := dir.ReadDir(128)
		scanned += len(siblings)
		if scanned > transcriptFamilyMaxProjectsEntries {
			l.setInitErr(uncertainTranscriptFamily("project bucket entries under %s exceed %d", projectsRoot, transcriptFamilyMaxProjectsEntries))
			return
		}
		for _, sibling := range siblings {
			if !sibling.IsDir() || identifier.ValidateProjectID(sibling.Name()) != nil {
				continue
			}
			bucket := filepath.Join(projectsRoot, sibling.Name())
			if bucketSet[bucket] {
				continue
			}
			if len(bucketSet) >= transcriptFamilyMaxBuckets {
				l.setInitErr(uncertainTranscriptFamily("project bucket set exceeds %d buckets", transcriptFamilyMaxBuckets))
				return
			}
			bucketSet[bucket] = true
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return
			}
			l.setInitErr(uncertainTranscriptFamily("list project buckets under %s: %v", projectsRoot, readErr))
			return
		}
	}
}

func sortTranscriptFamilyEntries(entries []hubcore.PastEntry) {
	slices.SortStableFunc(entries, func(a, b hubcore.PastEntry) int {
		return cmp.Or(
			cmp.Compare(cleanTranscriptFamilyStateDir(a.StateDir), cleanTranscriptFamilyStateDir(b.StateDir)),
			cmp.Compare(a.Row().ID, b.Row().ID),
		)
	})
}

// prepare advances the pass's incremental journal-claim preparation by at most
// budget work units. Each inspected entry, directory entry, bucket attempt and
// journal check consumes one unit. It is cancellable and resumable; a cancelled
// call closes any open directory handle while retaining completed work. ready
// becomes true when the initial pass scan completes; later prepare calls spend
// budget retrying unresolved uncertain journals.
func (l *transcriptFamilyLookup) prepare(ctx context.Context, budget int) (bool, error) {
	if err := ctx.Err(); err != nil {
		l.close()
		return false, err
	}
	if l.initErr != nil {
		return false, l.initErr
	}
	if l.prep == nil || l.evidence == nil {
		return false, uncertainTranscriptFamily("family lookup is not initialized")
	}
	prep := l.prep
	if prep.failure != nil {
		l.close()
		return false, prep.failure
	}
	if budget <= 0 {
		return prep.ready, nil
	}
	if prep.ready {
		if _, err := l.retryUncertainJournals(ctx, budget); err != nil {
			if ctx.Err() != nil {
				l.close()
				return false, ctx.Err()
			}
			return false, err
		}
		if err := ctx.Err(); err != nil {
			l.close()
			return false, err
		}
		return true, nil
	}
	steps := 0
	for steps < budget {
		if err := ctx.Err(); err != nil {
			l.close()
			return false, err
		}
		if prep.failure != nil {
			l.close()
			return false, prep.failure
		}
		if len(prep.queue) > 0 {
			key := prep.queue[0]
			journal, err := prepareFamilyJournal(ctx, key)
			if err != nil && ctx.Err() != nil {
				l.close()
				return false, ctx.Err()
			}
			if failure := l.recordJournalEvidence(key, journal.Edges, err, journal.Torn); failure != nil {
				prep.failure = failure
				l.close()
				return false, failure
			}
			prep.queue = prep.queue[1:]
			steps++
			continue
		}
		if prep.entriesIndex < len(l.entries) {
			key := l.entries[prep.entriesIndex].key
			prep.entriesIndex++
			if key.stateDir != "" && identifier.ValidateSessionID(key.id) == nil && !prep.unindexedRoots[key] {
				// byID already remembers every unique installed root. Only
				// ambiguous and derived rows need separate deduplication.
				if l.byID[key.id] < 0 {
					if len(prep.unindexedRoots) >= transcriptFamilyMaxJournalRoots {
						prep.failure = uncertainTranscriptFamily("journal root set exceeds %d", transcriptFamilyMaxJournalRoots)
						l.close()
						return false, prep.failure
					}
					prep.unindexedRoots[key] = true
				}
				prep.queue = append(prep.queue, key)
			}
			steps++
			continue
		}
		if prep.currentDir == nil {
			if prep.bucketIndex >= len(prep.canonicalBuckets) {
				prep.unindexedRoots = nil
				prep.ready = true
				l.close()
				return true, nil
			}
			bucket := prep.canonicalBuckets[prep.bucketIndex]
			dir, err := openTranscriptFamilyDir(schema.SessionsDir(bucket), bucket)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					prep.bucketIndex++
					steps++
					continue
				}
				l.close()
				return false, uncertainTranscriptFamily("open session bucket %s: %v", bucket, err)
			}
			prep.currentDir = dir
			prep.currentBucket = bucket
			steps++
			continue
		}
		remaining := budget - steps
		names, readErr := prep.currentDir.Readdirnames(min(128, remaining))
		steps += len(names)
		if len(names) == 0 && readErr == nil {
			bucket := prep.currentBucket
			l.close()
			return false, uncertainTranscriptFamily("read session bucket %s: empty read", bucket)
		}
		// Most names are sidecars or roots whose journals we already checked.
		// Only an unseen root needs a type check relative to the pinned bucket.
		for _, name := range names {
			key := newTranscriptFamilyKey(prep.currentBucket, name)
			if prep.unindexedRoots[key] || identifier.ValidateSessionID(name) != nil {
				continue
			}
			if i, ok := l.byID[name]; ok && i >= 0 && l.entries[i].key == key {
				continue
			}
			var st unix.Stat_t
			err := unix.Fstatat(int(prep.currentDir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW)
			if errors.Is(err, unix.ENOENT) {
				continue
			}
			if err != nil {
				l.close()
				return false, uncertainTranscriptFamily("stat session directory %s: %v", schema.SessionWorkDir(key.stateDir, name), err)
			}
			if st.Mode&unix.S_IFMT != unix.S_IFDIR {
				continue
			}
			if len(prep.unindexedRoots) >= transcriptFamilyMaxJournalRoots {
				prep.failure = uncertainTranscriptFamily("journal root set exceeds %d", transcriptFamilyMaxJournalRoots)
				l.close()
				return false, prep.failure
			}
			prep.unindexedRoots[key] = true
			prep.queue = append(prep.queue, key)
		}
		if readErr != nil {
			bucket := prep.currentBucket
			l.close()
			if errors.Is(readErr, io.EOF) {
				prep.bucketIndex++
				continue
			}
			return false, uncertainTranscriptFamily("read session bucket %s: %v", bucket, readErr)
		}
	}
	return prep.ready, nil
}

func (l *transcriptFamilyLookup) recordJournalEvidence(rootKey transcriptFamilyKey, edges []agent.DelegateFamilyEdge, readErr error, torn bool) error {
	if readErr != nil {
		return l.recordIssue(rootKey, nil)
	}
	for _, edge := range edges {
		if err := identifier.ValidateSessionID(edge.ChildSessionID); err != nil {
			return l.recordIssue(rootKey, nil)
		}
	}
	if torn {
		return l.recordIssue(rootKey, edges)
	}
	return l.addJournalClaims(rootKey, edges)
}

func (l *transcriptFamilyLookup) addJournalClaims(rootKey transcriptFamilyKey, edges []agent.DelegateFamilyEdge) error {
	ev := l.evidence
	for _, edge := range edges {
		set, exists := ev.claims[edge.ChildSessionID]
		if !exists && len(ev.claims) >= transcriptFamilyMaxJournalClaims {
			return uncertainTranscriptFamily("delegate journal claim set exceeds %d", transcriptFamilyMaxJournalClaims)
		}
		switch {
		case set.first == rootKey || set.second == rootKey:
			continue
		case set.first == (transcriptFamilyKey{}):
			set.first = rootKey
		case set.second == (transcriptFamilyKey{}):
			set.second = rootKey
		default:
			set.overflow = true
		}
		ev.claims[edge.ChildSessionID] = set
	}
	return nil
}

func (l *transcriptFamilyLookup) recordIssue(rootKey transcriptFamilyKey, edges []agent.DelegateFamilyEdge) error {
	ev := l.evidence
	if _, exists := ev.issues[rootKey]; !exists && len(ev.issues) >= transcriptFamilyMaxJournalIssues {
		return uncertainTranscriptFamily("uncertain journal set exceeds %d", transcriptFamilyMaxJournalIssues)
	}
	if ev.issueClaimCount+len(edges) > transcriptFamilyMaxJournalClaims {
		return uncertainTranscriptFamily("uncertain journal claims exceed %d", transcriptFamilyMaxJournalClaims)
	}
	claimed := make([]string, 0, len(edges))
	for _, edge := range edges {
		if err := identifier.ValidateSessionID(edge.ChildSessionID); err != nil {
			continue
		}
		if err := l.addJournalClaims(rootKey, []agent.DelegateFamilyEdge{edge}); err != nil {
			return err
		}
		claimed = append(claimed, edge.ChildSessionID)
	}
	ev.issues[rootKey] = transcriptFamilyJournalIssue{claims: claimed}
	ev.issueClaimCount += len(claimed)
	return nil
}

func (l *transcriptFamilyLookup) clearIssue(rootKey transcriptFamilyKey) {
	ev := l.evidence
	issue, ok := ev.issues[rootKey]
	if !ok {
		return
	}
	for _, childID := range issue.claims {
		l.removeClaim(childID, rootKey)
	}
	ev.issueClaimCount -= len(issue.claims)
	delete(ev.issues, rootKey)
}

func (l *transcriptFamilyLookup) removeClaim(childID string, rootKey transcriptFamilyKey) {
	ev := l.evidence
	set, ok := ev.claims[childID]
	if !ok {
		return
	}
	switch {
	case set.first == rootKey:
		set.first = set.second
		set.second = transcriptFamilyKey{}
	case set.second == rootKey:
		set.second = transcriptFamilyKey{}
	default:
		return
	}
	if set.first == (transcriptFamilyKey{}) && set.second == (transcriptFamilyKey{}) && !set.overflow {
		delete(ev.claims, childID)
		return
	}
	ev.claims[childID] = set
}

func prepareFamilyJournal(ctx context.Context, key transcriptFamilyKey) (agent.DelegateFamilyJournal, error) {
	return agent.ScanDelegateFamilyJournal(ctx, key.stateDir, key.id, func() {
		select {
		case <-ctx.Done():
		case <-time.After(transcriptPrepRest):
		}
	})
}

// retryUncertainJournals revisits at most budget unresolved issue journals
// once each; a later prepare wake can retry again if the disk input remains
// unclear.
func (l *transcriptFamilyLookup) retryUncertainJournals(ctx context.Context, budget int) (int, error) {
	ev := l.evidence
	if len(ev.issues) == 0 || budget <= 0 {
		return 0, nil
	}
	keys := make([]transcriptFamilyKey, 0, len(ev.issues))
	for key := range ev.issues {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b transcriptFamilyKey) int {
		return cmp.Or(cmp.Compare(cleanTranscriptFamilyStateDir(a.stateDir), cleanTranscriptFamilyStateDir(b.stateDir)), cmp.Compare(a.id, b.id))
	})
	start := l.prep.retryCursor % len(keys)
	attempts := min(budget, len(keys))
	used := 0
	for i := range attempts {
		key := keys[(start+i)%len(keys)]
		journal, err := prepareFamilyJournal(ctx, key)
		if err != nil && ctx.Err() != nil {
			return used, ctx.Err()
		}
		l.clearIssue(key)
		if failure := l.recordJournalEvidence(key, journal.Edges, err, journal.Torn); failure != nil {
			return used, failure
		}
		used++
	}
	l.prep.retryCursor = (start + attempts) % max(len(keys), 1)
	return used, nil
}

type transcriptMemberVersion struct {
	key       transcriptFamilyKey
	revision  uint64
	updatedAt time.Time
}

func (l *transcriptFamilyLookup) resolve(ctx context.Context, target hubcore.PastEntry) ([]hubcore.PastEntry, error) {
	members, _, err := l.observe(ctx, target)
	return members, err
}

// An independent CLI can update metadata without an index event. Compare the
// family bindings with the catalog, but take the version for this attempt from
// disk. Only these small stamps survive the fresh metadata and journal reads.
func (l *transcriptFamilyLookup) observe(ctx context.Context, target hubcore.PastEntry) ([]hubcore.PastEntry, []transcriptMemberVersion, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if l.prep == nil || !l.prep.ready {
		return nil, nil, uncertainTranscriptFamily("family lookup preparation is incomplete")
	}
	fresh := l.freshResolution()
	members, err := fresh.resolveTarget(ctx, target)
	if err != nil {
		return nil, nil, err
	}
	versions := make([]transcriptMemberVersion, len(members))
	for i, member := range members {
		key := newTranscriptFamilyKey(member.StateDir, member.Row().ID)
		result, ok := fresh.metas[key]
		if !ok || result.err != nil {
			return nil, nil, uncertainTranscriptFamily("missing member observation")
		}
		versions[i] = transcriptMemberVersion{key, result.meta.Revision, result.meta.UpdatedAt.UTC()}
	}
	return members, versions, nil
}

// Under sorted family claims, reread the members without rescanning the store.
func (l *transcriptFamilyLookup) revalidate(ctx context.Context, target hubcore.PastEntry, before []transcriptMemberVersion) ([]hubcore.PastEntry, error) {
	members, now, err := l.observe(ctx, target)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(before, now) {
		return nil, uncertainTranscriptFamily("family changed during admission")
	}
	return members, nil
}

func (l *transcriptFamilyLookup) freshResolution() *transcriptFamilyLookup {
	return &transcriptFamilyLookup{
		entries:      l.entries,
		byID:         l.byID,
		subagentRefs: l.subagentRefs,
		buckets:      l.buckets,
		locations:    make(map[string]transcriptFamilyLocationResult),
		metas:        make(map[transcriptFamilyKey]transcriptFamilyMetaResult),
		journals:     make(map[transcriptFamilyKey]transcriptFamilyJournalResult),
		evidence:     l.evidence,
		prep:         &transcriptFamilyPreparation{ready: true},
		initErr:      l.initErr,
	}
}

func (l *transcriptFamilyLookup) resolveTarget(ctx context.Context, target hubcore.PastEntry) ([]hubcore.PastEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if l.initErr != nil {
		return nil, l.initErr
	}
	targetID := target.Row().ID
	if strings.TrimSpace(targetID) == "" {
		return nil, uncertainTranscriptFamily("target has no session id")
	}
	targetEntry, err := l.entryForID(ctx, targetID)
	if err != nil {
		return nil, err
	}
	if cleanTranscriptFamilyStateDir(targetEntry.StateDir) != cleanTranscriptFamilyStateDir(target.StateDir) {
		return nil, uncertainTranscriptFamily("target %s is not in state directory %s", targetID, target.StateDir)
	}
	targetMeta, err := l.loadMeta(ctx, targetEntry)
	if err != nil {
		return nil, err
	}
	rootEntry := targetEntry
	rootMeta := targetMeta
	if targetMeta.IsSubagent {
		rootEntry, rootMeta, err = l.findRoot(ctx, targetEntry.Row().ID, targetMeta)
		if err != nil {
			return nil, err
		}
	}
	members, err := l.resolveFromRoot(ctx, rootEntry, rootMeta)
	if err != nil {
		return nil, err
	}
	if targetMeta.IsSubagent {
		found := slices.ContainsFunc(members, func(entry hubcore.PastEntry) bool {
			return newTranscriptFamilyKey(entry.StateDir, entry.Row().ID) == newTranscriptFamilyKey(targetEntry.StateDir, targetID)
		})
		if !found {
			return nil, uncertainTranscriptFamily("delegate %s has no committed edge under root %s", targetID, rootEntry.Row().ID)
		}
	}
	if err := l.verifyJournalClaims(ctx, rootEntry, members); err != nil {
		return nil, err
	}
	return members, nil
}

func (l *transcriptFamilyLookup) entryForID(ctx context.Context, id string) (hubcore.PastEntry, error) {
	if err := ctx.Err(); err != nil {
		return hubcore.PastEntry{}, err
	}
	if err := identifier.ValidateSessionID(id); err != nil {
		return hubcore.PastEntry{}, uncertainTranscriptFamily("invalid session id %q", id)
	}
	i, ok := l.byID[id]
	if !ok {
		return hubcore.PastEntry{}, uncertainTranscriptFamily("session %s is not in the installed catalog", id)
	}
	if i < 0 {
		return hubcore.PastEntry{}, uncertainTranscriptFamily("session %s lacks a unique installed catalog row", id)
	}
	binding := l.entries[i]
	if binding.key.stateDir == "" {
		return hubcore.PastEntry{}, uncertainTranscriptFamily("session %s has no state directory", id)
	}
	if err := l.verifyUniqueLocation(ctx, id, binding.key.stateDir); err != nil {
		return hubcore.PastEntry{}, err
	}
	return hubcore.NewPastEntryFromMeta(schema.SessionMeta{
		ID: id, IsSubagent: binding.subagent, ParentSessionID: binding.parent,
		JobTreeRootSessionID: binding.root, ACPHarness: binding.harness, WorkspaceRef: binding.workspace,
		Revision: binding.revision, UpdatedAt: binding.updatedAt,
	}, binding.key.stateDir), nil
}

// verifyUniqueLocation proves that the installed row's bucket is the only
// physical bucket that holds metadata or a deletion tombstone for id across
// the pass's known project buckets.
func (l *transcriptFamilyLookup) verifyUniqueLocation(ctx context.Context, id, wantStateDir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if cached, ok := l.locations[id]; ok {
		return cached.err
	}
	wantDir := cleanTranscriptFamilyStateDir(wantStateDir)
	var found []string
	for _, bucket := range l.buckets {
		if err := ctx.Err(); err != nil {
			return err
		}
		present, err := transcriptFamilyRegularPresent(bucket, schema.SessionMetaPath(bucket, id))
		if err != nil {
			result := transcriptFamilyLocationResult{err: uncertainTranscriptFamily("inspect session %s in %s: %v", id, bucket, err)}
			l.locations[id] = result
			return result.err
		}
		if present {
			found = append(found, bucket)
		}
		tombstonePath := filepath.Join(schema.SessionsDir(bucket), id+schema.SessionMetaTombstoneSuffix)
		tombstoned, err := transcriptFamilyRegularPresent(bucket, tombstonePath)
		if err != nil {
			result := transcriptFamilyLocationResult{err: uncertainTranscriptFamily("check tombstone for %s in %s: %v", id, bucket, err)}
			l.locations[id] = result
			return result.err
		}
		if tombstoned {
			found = append(found, "tombstone:"+bucket)
		}
	}
	var result transcriptFamilyLocationResult
	switch {
	case len(found) == 0:
		result.err = uncertainTranscriptFamily("session %s has no metadata in any known bucket", id)
	case len(found) > 1:
		result.err = uncertainTranscriptFamily("session %s is present in %d buckets: %v", id, len(found), found)
	case found[0] != wantDir:
		result.err = uncertainTranscriptFamily("session %s location %s disagrees with catalog bucket %s", id, found[0], wantDir)
	}
	l.locations[id] = result
	return result.err
}

func (l *transcriptFamilyLookup) loadMeta(ctx context.Context, entry hubcore.PastEntry) (schema.SessionMeta, error) {
	if err := ctx.Err(); err != nil {
		return schema.SessionMeta{}, err
	}
	key := newTranscriptFamilyKey(entry.StateDir, entry.Row().ID)
	if cached, ok := l.metas[key]; ok {
		return cached.meta, cached.err
	}
	result := l.readMeta(entry)
	if result.err != nil && ctx.Err() != nil {
		return schema.SessionMeta{}, ctx.Err()
	}
	l.metas[key] = result
	return result.meta, result.err
}

func (l *transcriptFamilyLookup) readMeta(entry hubcore.PastEntry) transcriptFamilyMetaResult {
	row := entry.Row()
	id := row.ID
	if err := identifier.ValidateSessionID(id); err != nil {
		return transcriptFamilyMetaResult{err: uncertainTranscriptFamily("invalid session id %q", id)}
	}
	if cleanTranscriptFamilyStateDir(entry.StateDir) == "" {
		return transcriptFamilyMetaResult{err: uncertainTranscriptFamily("session %s has no state directory", id)}
	}
	tombstonePath := filepath.Join(schema.SessionsDir(entry.StateDir), id+schema.SessionMetaTombstoneSuffix)
	tombstoned, err := transcriptFamilyRegularPresent(entry.StateDir, tombstonePath)
	if err != nil {
		return transcriptFamilyMetaResult{err: uncertainTranscriptFamily("check tombstone for %s: %v", id, err)}
	}
	if tombstoned {
		return transcriptFamilyMetaResult{err: uncertainTranscriptFamily("session %s is tombstoned", id)}
	}
	meta, err := transcriptFamilyLoadMeta(entry.StateDir, id)
	if err != nil {
		return transcriptFamilyMetaResult{err: uncertainTranscriptFamily("load current metadata for %s: %v", id, err)}
	}
	if meta.ID != row.ID || meta.IsSubagent != row.IsSubagent ||
		meta.ParentSessionID != row.ParentSessionID ||
		meta.JobTreeRootSessionID != row.JobTreeRootSessionID ||
		meta.ACPHarness != row.ACPHarness {
		return transcriptFamilyMetaResult{err: uncertainTranscriptFamily("catalog row for %s is stale against current metadata", id)}
	}
	return transcriptFamilyMetaResult{meta: meta}
}

func (l *transcriptFamilyLookup) journalFor(ctx context.Context, rootEntry hubcore.PastEntry) (agent.DelegateFamilyJournal, error) {
	if err := ctx.Err(); err != nil {
		return agent.DelegateFamilyJournal{}, err
	}
	key := newTranscriptFamilyKey(rootEntry.StateDir, rootEntry.Row().ID)
	if cached, ok := l.journals[key]; ok {
		return cached.journal, cached.err
	}
	journal, err := agent.ReadDelegateFamilyJournal(ctx, rootEntry.StateDir, rootEntry.Row().ID)
	if err != nil {
		if ctx.Err() != nil {
			return agent.DelegateFamilyJournal{}, ctx.Err()
		}
		err = uncertainTranscriptFamily("read delegate journal for %s: %v", rootEntry.Row().ID, err)
	}
	l.journals[key] = transcriptFamilyJournalResult{journal: journal, err: err}
	return journal, err
}

// verifyJournalClaims proves that the resolved root owns every delegate member
// through exactly one committed journal and that no other journal claims the
// root or any member as its child.
func (l *transcriptFamilyLookup) verifyJournalClaims(ctx context.Context, rootEntry hubcore.PastEntry, members []hubcore.PastEntry) error {
	if l.evidence == nil {
		return uncertainTranscriptFamily("family lookup preparation evidence is missing")
	}
	if err := l.verifyUncertainIssues(ctx, rootEntry, members); err != nil {
		return err
	}
	rootKey := newTranscriptFamilyKey(rootEntry.StateDir, rootEntry.Row().ID)
	for _, member := range members {
		if err := ctx.Err(); err != nil {
			return err
		}
		memberID := member.Row().ID
		claimed := l.evidence.claims[memberID]
		if newTranscriptFamilyKey(member.StateDir, memberID) == rootKey {
			if claimed.hasAny() {
				return uncertainTranscriptFamily("root %s is claimed as a delegate child by another journal", memberID)
			}
			continue
		}
		if !claimed.ownsExactly(rootKey) {
			return uncertainTranscriptFamily("delegate %s does not have exactly one committed journal root", memberID)
		}
	}
	return nil
}

// verifyUncertainIssues refuses membership while an uncertain journal could
// share a concrete storage scope with the family. Different canonical
// projects roots (independent state homes) are disjoint: delegate paths stay
// inside the root's own storage root. Any inability to establish that concrete
// scope proof defers the candidate until a later prepare retry resolves or
// refreshes the issue.
func (l *transcriptFamilyLookup) verifyUncertainIssues(ctx context.Context, rootEntry hubcore.PastEntry, members []hubcore.PastEntry) error {
	if len(l.evidence.issues) == 0 {
		return nil
	}
	rootKey := newTranscriptFamilyKey(rootEntry.StateDir, rootEntry.Row().ID)
	for issueKey := range l.evidence.issues {
		if err := ctx.Err(); err != nil {
			return err
		}
		if issueKey == rootKey {
			return uncertainTranscriptFamily("root journal %s is uncertain", issueKey.id)
		}
		issueRoot, ok := transcriptFamilyConcreteScope(issueKey.stateDir)
		if !ok {
			return uncertainTranscriptFamily("journal %s has uncertain evidence outside a canonical project bucket", issueKey.id)
		}
		for _, member := range members {
			if issueKey.id == member.Row().ID {
				return uncertainTranscriptFamily("uncertain journal %s names family member %s", issueKey.id, member.Row().ID)
			}
			memberRoot, ok := transcriptFamilyConcreteScope(member.StateDir)
			if !ok || memberRoot == issueRoot {
				return uncertainTranscriptFamily("uncertain journal %s may intersect %s", issueKey.id, member.Row().ID)
			}
		}
	}
	return nil
}

func transcriptFamilyConcreteScope(stateDir string) (string, bool) {
	resolved, ok := identifier.ResolveCleanOK(stateDir)
	if !ok {
		return "", false
	}
	return transcriptFamilyCanonicalProjectsRoot(resolved)
}

func (l *transcriptFamilyLookup) findRoot(ctx context.Context, childID string, childMeta schema.SessionMeta) (hubcore.PastEntry, schema.SessionMeta, error) {
	declaredRoot := ""
	recordRoot := func(meta schema.SessionMeta) error {
		rootID := strings.TrimSpace(meta.JobTreeRootSessionID)
		if rootID == "" {
			return nil
		}
		if err := identifier.ValidateSessionID(rootID); err != nil {
			return uncertainTranscriptFamily("invalid job tree root id %q", rootID)
		}
		if declaredRoot == "" {
			declaredRoot = rootID
			return nil
		}
		if declaredRoot != rootID {
			return uncertainTranscriptFamily("conflicting job tree roots %s and %s for %s", declaredRoot, rootID, childID)
		}
		return nil
	}
	seen := map[string]bool{childID: true}
	currentMeta := childMeta
	for hops := 0; ; hops++ {
		if err := ctx.Err(); err != nil {
			return hubcore.PastEntry{}, schema.SessionMeta{}, err
		}
		if hops >= transcriptFamilyMaxDepth {
			return hubcore.PastEntry{}, schema.SessionMeta{}, uncertainTranscriptFamily("delegate %s ancestry exceeds depth bound", childID)
		}
		if err := recordRoot(currentMeta); err != nil {
			return hubcore.PastEntry{}, schema.SessionMeta{}, err
		}
		parentID := strings.TrimSpace(currentMeta.ParentSessionID)
		if parentID == "" {
			return hubcore.PastEntry{}, schema.SessionMeta{}, uncertainTranscriptFamily("delegate %s has no resolvable root", childID)
		}
		if err := identifier.ValidateSessionID(parentID); err != nil {
			return hubcore.PastEntry{}, schema.SessionMeta{}, uncertainTranscriptFamily("invalid parent session id %q", parentID)
		}
		if seen[parentID] {
			return hubcore.PastEntry{}, schema.SessionMeta{}, uncertainTranscriptFamily("delegate %s ancestry cycles at %s", childID, parentID)
		}
		seen[parentID] = true
		parentEntry, err := l.entryForID(ctx, parentID)
		if err != nil {
			return hubcore.PastEntry{}, schema.SessionMeta{}, err
		}
		parentMeta, err := l.loadMeta(ctx, parentEntry)
		if err != nil {
			return hubcore.PastEntry{}, schema.SessionMeta{}, err
		}
		if !parentMeta.IsSubagent {
			rootID := parentEntry.Row().ID
			if declaredRoot != "" && declaredRoot != rootID {
				return hubcore.PastEntry{}, schema.SessionMeta{}, uncertainTranscriptFamily("delegate %s declares root %s but parent chain reaches %s", childID, declaredRoot, rootID)
			}
			if metaRoot := strings.TrimSpace(parentMeta.JobTreeRootSessionID); metaRoot != "" && metaRoot != rootID {
				return hubcore.PastEntry{}, schema.SessionMeta{}, uncertainTranscriptFamily("root %s names another job tree root %s", rootID, metaRoot)
			}
			return parentEntry, parentMeta, nil
		}
		currentMeta = parentMeta
	}
}

func (l *transcriptFamilyLookup) resolveFromRoot(ctx context.Context, rootEntry hubcore.PastEntry, rootMeta schema.SessionMeta) ([]hubcore.PastEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rootID := rootEntry.Row().ID
	if rootMeta.IsSubagent {
		return nil, uncertainTranscriptFamily("root %s is marked as a delegate", rootID)
	}
	if metaRoot := strings.TrimSpace(rootMeta.JobTreeRootSessionID); metaRoot != "" && metaRoot != rootID {
		return nil, uncertainTranscriptFamily("root %s names another job tree root %s", rootID, metaRoot)
	}
	journal, err := l.journalFor(ctx, rootEntry)
	if err != nil {
		return nil, err
	}
	if journal.Torn {
		return nil, uncertainTranscriptFamily("delegate journal for %s has an incomplete trailing batch", rootID)
	}
	if len(journal.Edges)+1 > transcriptFamilyMaxMembers {
		return nil, uncertainTranscriptFamily("delegate family for %s exceeds member bound", rootID)
	}
	byDelegate := make(map[string]agent.DelegateFamilyEdge, len(journal.Edges))
	byChild := make(map[string]struct{}, len(journal.Edges))
	for _, edge := range journal.Edges {
		if strings.TrimSpace(edge.DelegateID) == "" {
			return nil, uncertainTranscriptFamily("delegate journal for %s has an empty delegate id", rootID)
		}
		if _, duplicate := byDelegate[edge.DelegateID]; duplicate {
			return nil, uncertainTranscriptFamily("delegate journal for %s repeats delegate id %s", rootID, edge.DelegateID)
		}
		if err := identifier.ValidateSessionID(edge.ChildSessionID); err != nil {
			return nil, uncertainTranscriptFamily("delegate %s has invalid child session id %q", edge.DelegateID, edge.ChildSessionID)
		}
		if refChildID, ok := agent.DelegateTranscriptRefChildID(edge.TranscriptRef); !ok || refChildID != edge.ChildSessionID {
			return nil, uncertainTranscriptFamily("delegate %s transcript ref does not name its child session", edge.DelegateID)
		}
		if edge.OwnerSessionID != rootID {
			return nil, uncertainTranscriptFamily("delegate %s is owned by %s, not journal root %s", edge.DelegateID, edge.OwnerSessionID, rootID)
		}
		if edge.ChildSessionID == rootID {
			return nil, uncertainTranscriptFamily("delegate %s aliases its root session %s", edge.DelegateID, rootID)
		}
		if _, duplicate := byChild[edge.ChildSessionID]; duplicate {
			return nil, uncertainTranscriptFamily("delegate journal for %s aliases child session %s", rootID, edge.ChildSessionID)
		}
		byDelegate[edge.DelegateID] = edge
		byChild[edge.ChildSessionID] = struct{}{}
	}
	expectedParent := make(map[string]string, len(byDelegate))
	for delegateID := range byDelegate {
		depth, parentSessionID, err := l.delegateChain(byDelegate, delegateID, rootID)
		if err != nil {
			return nil, err
		}
		if depth > transcriptFamilyMaxDepth {
			return nil, uncertainTranscriptFamily("delegate family for %s exceeds depth bound", rootID)
		}
		expectedParent[delegateID] = parentSessionID
	}

	members := []hubcore.PastEntry{rootEntry}
	memberKeys := map[transcriptFamilyKey]bool{newTranscriptFamilyKey(rootEntry.StateDir, rootID): true}
	for _, edge := range journal.Edges {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		childEntry, err := l.entryForID(ctx, edge.ChildSessionID)
		if err != nil {
			return nil, err
		}
		childMeta, err := l.loadMeta(ctx, childEntry)
		if err != nil {
			return nil, err
		}
		if !childMeta.IsSubagent {
			return nil, uncertainTranscriptFamily("delegate %s metadata is not a subagent", edge.ChildSessionID)
		}
		if childMeta.ParentSessionID != expectedParent[edge.DelegateID] {
			return nil, uncertainTranscriptFamily("delegate %s parent session does not match its journal edge", edge.ChildSessionID)
		}
		if childMeta.JobTreeRootSessionID != rootID {
			return nil, uncertainTranscriptFamily("delegate %s job tree root does not match %s", edge.ChildSessionID, rootID)
		}
		if childMeta.ACPHarness != edge.ACPHarness {
			return nil, uncertainTranscriptFamily("delegate %s harness does not match its journal edge", edge.ChildSessionID)
		}
		key := newTranscriptFamilyKey(childEntry.StateDir, edge.ChildSessionID)
		if memberKeys[key] {
			return nil, uncertainTranscriptFamily("delegate family repeats member %s", edge.ChildSessionID)
		}
		memberKeys[key] = true
		members = append(members, childEntry)
	}

	for _, member := range members {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for _, key := range l.subagentRefs[member.Row().ID] {
			if !memberKeys[key] {
				return nil, uncertainTranscriptFamily("installed subagent %s references %s without a committed delegate edge", key.id, member.Row().ID)
			}
		}
	}
	sortTranscriptFamilyEntries(members)
	return members, nil
}

func (l *transcriptFamilyLookup) delegateChain(byDelegate map[string]agent.DelegateFamilyEdge, delegateID, rootID string) (int, string, error) {
	seen := make(map[string]bool)
	cur := delegateID
	depth := 1
	for {
		if seen[cur] {
			return 0, "", uncertainTranscriptFamily("delegate parentage cycles at %s", cur)
		}
		seen[cur] = true
		edge, ok := byDelegate[cur]
		if !ok {
			return 0, "", uncertainTranscriptFamily("delegate %s references a missing delegate edge", cur)
		}
		if edge.ParentDelegateID == "" {
			if edge.VisibleSessionID != "" && edge.VisibleSessionID != rootID {
				return 0, "", uncertainTranscriptFamily("delegate %s visible session %s is not root %s", edge.DelegateID, edge.VisibleSessionID, rootID)
			}
			if cur == delegateID {
				return depth, rootID, nil
			}
			original := byDelegate[delegateID]
			parent := byDelegate[original.ParentDelegateID]
			return depth, parent.ChildSessionID, nil
		}
		parent, ok := byDelegate[edge.ParentDelegateID]
		if !ok {
			return 0, "", uncertainTranscriptFamily("delegate %s references missing parent delegate %s", edge.DelegateID, edge.ParentDelegateID)
		}
		if edge.VisibleSessionID != "" && edge.VisibleSessionID != parent.ChildSessionID {
			return 0, "", uncertainTranscriptFamily("delegate %s visible session does not match parent delegate %s", edge.DelegateID, edge.ParentDelegateID)
		}
		cur = edge.ParentDelegateID
		depth++
		if depth > transcriptFamilyMaxDepth+1 {
			return 0, "", uncertainTranscriptFamily("delegate parentage exceeds depth bound")
		}
	}
}
