package hub

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"log/slog"
	"math"
	"reflect"
	"slices"
	"sync"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/hubapi"
)

// JavaScript transports revisions as numbers. Never publish a value that cannot
// round-trip through Number.MAX_SAFE_INTEGER.
const maxNavigationSafeInteger uint64 = 9_007_199_254_740_991

// Named service defaults make the retained-cache and independent-build bounds
// observable rather than hiding protocol behavior in constructor literals.
// defaultNavigationCacheBytes lives with the hub config defaults because
// hub.toml navigation_cache_bytes sets it.
const (
	defaultNavigationCacheEntries = 256
	defaultNavigationBuildTimeout = 15 * time.Second
	defaultNavigationRetryAfter   = 5 * time.Second
)

// buildNavigationServiceProjectionContext is a narrow test seam proving
// resource misses reuse the retained core projection rather than rebuilding it.
var buildNavigationServiceProjectionContext = buildNavigationProjection

// These narrow seams make cancellation at the publication linearization point
// and during a large string fingerprint deterministic in tests. Production
// behavior is only the context check shown here.
var navigationBeforeSnapshotCommit = func(context.Context) {}

var navigationFingerprintStringChunkContext = func(ctx context.Context, _ string) error {
	return ctx.Err()
}

var navigationPublicationCommittedLocked = func(*NavigationService) {}

// navigationRefreshTicketAttached is a deterministic test seam for observing
// the causal cutoff while the service lock is held. Production leaves it nil.
var navigationRefreshTicketAttached = func(*NavigationService, *navigationBuildFlight) {}

var navigationBeforePublicationDrainLock = func() {}

var navigationPendingCleared = func() {}

// navigationReadV3MissingCaptured is a deterministic test seam after ReadV3
// observes a missing resource and releases the service lock. Production leaves
// it as a no-op.
var navigationReadV3MissingCaptured = func() {}

type navigationSourceRevision struct {
	Inputs uint64
	Remote uint64
}

type navigationSourceSnapshot struct {
	Inputs       navigationBuildInputs
	NextBoundary time.Time
	// Stats carries the capture's phase timings and session counts; the
	// service fills in the later phases.
	Stats navigationBuildStats
}

type navigationSource interface {
	Revision() navigationSourceRevision
	Capture(context.Context, string, time.Time) (navigationSourceSnapshot, error)
}

type navigationChangeHint struct {
	Projects []string
	// Sources marks a change to the source set or its liveness. It forces a
	// manifest target even when the rebuild's fingerprint is unchanged, so a
	// client whose cached manifest predates the hub's current one re-reads
	// it; without the forced target a client that missed an earlier
	// publication could stay stale indefinitely.
	Sources           bool
	Time              bool
	AllLoadedProjects bool
	SessionArchive    bool
}

type navigationServiceConfig struct {
	Source       navigationSource
	Generation   func() (string, error)
	Now          func() time.Time
	NewTimer     func(time.Duration) navigationTimer
	BuildTimeout time.Duration
	RetryAfter   time.Duration
	// Log receives one line per slow or periodic build and per failed
	// build, timed out or not. Nil disables them.
	Log *slog.Logger
	// historyEntries and historyBytes override the default delta-history
	// retention. historyBytes carries the hub's navigation_cache_bytes
	// config (zero uses the default budget); historyEntries is a test seam
	// that forces eviction with small fixtures.
	historyEntries int
	historyBytes   int64
	// statsSlow overrides the slow-build threshold for build stats lines.
	statsSlow time.Duration
	// SubagentParent names the row a session hangs under and how: kind is
	// "subagent" for a subagent's parent and "fork" for a fork original's
	// continuation, or "session" for an equivalent stable workspace identity.
	// The location alias walks local hops to an indexed row; remote sources
	// resolve the whole ancestry in one hop. An empty parent means no hop;
	// source failure is an error, not evidence of absence. Nil disables the alias.
	SubagentParent func(ctx context.Context, ref string) (parent, kind string, err error)
}

type navigationTimer interface {
	C() <-chan time.Time
	Stop() bool
}

type realNavigationTimer struct{ timer *time.Timer }

func (t realNavigationTimer) C() <-chan time.Time { return t.timer.C }
func (t realNavigationTimer) Stop() bool          { return t.timer.Stop() }

type navigationResourceState struct {
	Revision     uint64
	Fingerprint  navigationFingerprint
	Present      bool
	Dependencies []navigationResourceKey // semantic target-bearing keys
}

type navigationAliasServed struct {
	revision     uint64
	topLevelRef  string
	rootRevision uint64
	gone         bool
}

// maxNavigationAliasServed bounds aliasServed. Past it the memory resets and
// its highest revision becomes a floor for every later answer.
// maxNavigationAbsentLocations bounds absent location tombstones retained in
// s.resources; pruned tombstones fold their revision into absentLocationFloor.
const (
	maxNavigationAliasServed     = 4096
	maxNavigationAbsentLocations = 4096
)

type navigationCoreSnapshot struct {
	projection   navigationProjection // immutable deep snapshot; never source aliases
	source       navigationSourceRevision
	epoch        uint64
	nextBoundary time.Time
}

type navigationBuildFlight struct {
	done      chan struct{}
	changes   map[navigationResourceKey]bool
	err       error
	id        uint64
	hint      navigationChangeHint
	mutated   bool
	mutation  hubapi.NavigationMutation
	finalized bool
	tickets   []*navigationRefreshTicket
}

type navigationRefreshTicket struct {
	done      chan struct{}
	outcome   hubapi.NavigationMutation
	err       error
	completed bool
}

type navigationServiceStats struct {
	CoreBuilds uint64
}

type NavigationServiceStats = navigationServiceStats
type NavigationResourceKey = navigationResourceKey

// NavigationService owns the coherent, revisioned navigation generation for a
// single hub. Its source capture and pure projection are separated so a changed
// source can never publish an incoherent projection under an older key.
type NavigationService struct {
	// Shared by the attention loop and this hub's bound Manager operations.
	roster attentionBroker
	mu     sync.Mutex

	source        navigationSource
	deleteSession sessionDeleteHandler
	generation    string
	genErr        error
	now           func() time.Time
	newTimer      func(time.Duration) navigationTimer
	buildTimeout  time.Duration
	retryAfter    time.Duration
	history       *navigationHistory
	// subagentParent is the alias resolver's hop function; nil disables it.
	subagentParent func(context.Context, string) (string, string, error)
	// aliasServed remembers, per location key that is not a present row, the
	// last revision an alias or gone answer used, so revisions never move
	// backward when the answer changes shape. It is bounded; entries drop once
	// the key becomes a present row.
	aliasServed map[navigationResourceKey]navigationAliasServed
	// aliasServedFloor is the highest revision aliasServed ever forgot. Every
	// alias or gone answer stays above it, so forgetting cannot move a
	// revision backward.
	aliasServedFloor uint64
	// absentLocationFloor is the highest revision held by an evicted absent
	// location tombstone. Kept separate from aliasServedFloor so reading pruned
	// or unknown locations does not populate aliasServed and thrash live aliases.
	absentLocationFloor uint64

	core                *navigationCoreSnapshot
	resources           map[navigationResourceKey]navigationResourceState // includes tombstones
	sequence            uint64
	epoch               uint64
	flight              *navigationBuildFlight
	buildID             uint64
	coreBuilds          uint64
	wake                chan struct{}
	lifecycleCtx        context.Context
	lifecycleCancel     context.CancelFunc
	lifecycleWG         sync.WaitGroup
	lifecycleStopped    bool
	publications        []appwire.NavigationInvalidatedPayload
	publicationReady    chan struct{}
	pendingHint         navigationChangeHint
	pendingInvalidation bool
	pendingEpoch        uint64
	// nextAttemptAt is the earliest time a failed forced refresh of the
	// pending invalidation may be attempted again; zero means the next
	// attempt is not paced. See refreshPending.
	nextAttemptAt time.Time
	statsLog      navigationBuildStatsLog
}

func newNavigationService(cfg navigationServiceConfig) *NavigationService {
	generation := cfg.Generation
	if generation == nil {
		generation = newNavigationGenerationID
	}
	id, err := generation()
	if err == nil && !validNavigationETagGeneration(id) {
		err = errors.New("navigation generation is invalid")
	}
	now := cfg.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	newTimer := cfg.NewTimer
	if newTimer == nil {
		newTimer = func(delay time.Duration) navigationTimer {
			return realNavigationTimer{timer: time.NewTimer(delay)}
		}
	}
	lifecycleCtx, lifecycleCancel := context.WithCancel(context.Background())
	if cfg.BuildTimeout <= 0 {
		cfg.BuildTimeout = defaultNavigationBuildTimeout
	}
	if cfg.RetryAfter <= 0 {
		cfg.RetryAfter = defaultNavigationRetryAfter
	}
	historyEntries, historyBytes := defaultNavigationCacheEntries, defaultNavigationCacheBytes
	if cfg.historyEntries > 0 {
		historyEntries = cfg.historyEntries
	}
	if cfg.historyBytes > 0 {
		historyBytes = cfg.historyBytes
	}
	return &NavigationService{
		source:           cfg.Source,
		generation:       id,
		genErr:           err,
		now:              now,
		newTimer:         newTimer,
		buildTimeout:     cfg.BuildTimeout,
		statsLog:         navigationBuildStatsLog{log: cfg.Log, slow: cfg.statsSlow, lastLogged: now()},
		retryAfter:       cfg.RetryAfter,
		history:          newNavigationHistory(historyEntries, historyBytes),
		subagentParent:   cfg.SubagentParent,
		aliasServed:      make(map[navigationResourceKey]navigationAliasServed),
		resources:        make(map[navigationResourceKey]navigationResourceState),
		wake:             make(chan struct{}, 1),
		publicationReady: make(chan struct{}, 1),
		lifecycleCtx:     lifecycleCtx,
		lifecycleCancel:  lifecycleCancel,
	}
}

func newNavigationGenerationID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("navigation generation: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

// An indexed location already names its project as a dependency, so a
// changed placement targets that project without a wildcard or another read.
func (s *NavigationService) hasSessionProject(decisionID string) bool {
	if s == nil {
		return false
	}
	ref := appRefFromRouteID(decisionID)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.core != nil && s.core.projection.locations[ref].ProjectKey != ""
}

// Invalidate marks source-side state dirty and immediately resets a scheduler
// wait. Task 7 owns producer hooks; this method is intentionally idempotent.
func (s *NavigationService) Invalidate(hint navigationChangeHint) {
	s.mu.Lock()
	s.epoch++
	// Keep the hint until the scheduler consumes it.  In particular, a source
	// wake must result in a forced capture; a normal scheduler build is not a
	// publication operation.
	s.pendingHint = mergeNavigationChangeHints(s.pendingHint, hint)
	s.pendingInvalidation = true
	s.pendingEpoch++
	// A fresh invalidation resets any failed-refresh pacing: the new attempt
	// is a first try for this epoch, not a retry, and must not inherit the
	// older failure's deadline. (Persistent failure re-arms a fresh deadline
	// on its own next failure.)
	s.nextAttemptAt = time.Time{}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Capability is nil when generation construction failed. That omission is
// deliberate: clients must not receive a malformed/unstable navigation surface.
func (s *NavigationService) Capability() *appwire.NavigationCapability {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.genErr != nil {
		return nil
	}
	return &appwire.NavigationCapability{Version: 1, GenerationID: s.generation, Sequence: s.sequence, ReadVersions: []int{3}}
}

// EmptyMutation returns the current navigation generation with no invalidation
// targets for an idempotent mutation that changed no durable state.
func (s *NavigationService) EmptyMutation() appwire.NavigationMutation {
	mutation := appwire.NavigationMutation{Targets: []appwire.NavigationInvalidationTarget{}}
	if capability := s.Capability(); capability != nil {
		mutation.GenerationID = capability.GenerationID
	}
	return mutation
}

func (s *NavigationService) Stats() NavigationServiceStats {
	s.mu.Lock()
	stats := navigationServiceStats{CoreBuilds: s.coreBuilds}
	s.mu.Unlock()
	return stats
}

// CurrentRevision is assertion-oriented. HTTP must pass a semantic, unversioned
// key directly to readV3, which captures its version and projection in
// one transaction; a VersionedKey then read sequence is racy.
func (s *NavigationService) CurrentRevision(key navigationResourceKey) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resources[key.Semantic()].Revision
}

// VersionedKey atomically obtains the current semantic resource version. It is
// paired internally with the immutable core projection selected by
// readV3, so a new projection's bytes cannot enter an old cache key.
func (s *NavigationService) VersionedKey(ctx context.Context, key navigationResourceKey) (NavigationResourceKey, error) {
	_, versioned, _, err := s.versionedCore(ctx, key)
	return versioned, err
}

type navigationReadResult struct {
	Response appwire.NavigationReadResponse
	// DeltaFallback is set when a retained base was found but the delta
	// representation had to be abandoned, so the response is a full snapshot
	// and the caller should log why.
	DeltaFallback error
}

func (s *NavigationService) versionedCore(ctx context.Context, key navigationResourceKey) (*navigationBuildFlight, navigationResourceKey, navigationProjection, error) {
	flight, err := s.ensureSnapshot(ctx, false, nil)
	if err != nil {
		return nil, navigationResourceKey{}, navigationProjection{}, err
	}
	semantic := key.Semantic()
	var chain *navigationAliasChain
	for {
		versioned, projection, needChain, err := s.selectLocked(key, semantic, chain)
		if !needChain {
			if err != nil {
				return nil, navigationResourceKey{}, navigationProjection{}, err
			}
			return flight, versioned, projection, nil
		}
		// The parent chain comes from the source of truth outside the core, so
		// it is walked without s.mu. It only names candidate ancestors; which
		// one is indexed, and everything served for it, is decided from the
		// core selected under the lock on the next pass.
		chain, err = s.subagentChain(ctx, semantic.ID)
		if err != nil {
			return nil, navigationResourceKey{}, navigationProjection{}, navigationUnavailable(err)
		}
	}
}

// selectLocked binds key to the current core and its version. It reports
// needChain when the key is a location that is not a present row and the
// alias's parent chain has not been walked yet.
func (s *NavigationService) selectLocked(key, semantic navigationResourceKey, chain *navigationAliasChain) (navigationResourceKey, navigationProjection, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.core == nil {
		return navigationResourceKey{}, navigationProjection{}, false, errors.New("navigation core unavailable")
	}
	state, ok := s.resources[semantic]
	isLocation := semantic.Kind == navigationResourceLocation
	versioned := key.canonical()
	versioned.Generation = s.generation
	if isLocation && !state.Present {
		if s.subagentParent != nil && chain == nil {
			return navigationResourceKey{}, navigationProjection{}, true, nil
		}
		if projection, revision, found := s.aliasProjectionLocked(semantic, state.Revision, chain); found {
			versioned.Revision = revision
			return versioned, projection, false, nil
		}
		if chain != nil && chain.remote && len(chain.ancestors) != 0 {
			// The source proved this ref exists. A lagging controller snapshot
			// cannot turn that positive evidence into an authoritative deletion.
			return navigationResourceKey{}, navigationProjection{}, false, navigationUnavailable(errors.New("remote navigation root not indexed"))
		}
		// A location that is neither indexed nor reachable through a root is
		// gone, not unavailable: retrying will not change the answer.
		return navigationResourceKey{}, navigationProjection{}, false, navigationNotFoundError{
			kind:       semantic.Kind,
			known:      true,
			generation: s.generation,
			revision:   s.goneRevisionLocked(semantic, state.Revision),
		}
	}
	if !ok {
		return navigationResourceKey{}, navigationProjection{}, false, navigationNotFoundError{kind: semantic.Kind}
	}
	if !state.Present {
		return navigationResourceKey{}, navigationProjection{}, false, navigationNotFoundError{
			kind:       semantic.Kind,
			known:      true,
			generation: s.generation,
			revision:   state.Revision,
		}
	}
	// The key's revision covers every catalog's project with the key, so a
	// read naming a catalog that has none is answered here: gone at the key's
	// revision, as a project that moved catalogs is, so a client locates the
	// session again rather than retrying.
	if semantic.Kind == navigationResourceProject && versioned.Catalog != "" {
		if _, found := s.core.projection.projectIn(versioned.Catalog, versioned.ProjectKey); !found {
			return navigationResourceKey{}, navigationProjection{}, false, navigationNotFoundError{
				kind:       semantic.Kind,
				known:      true,
				generation: s.generation,
				revision:   state.Revision,
			}
		}
	}
	versioned.Revision = state.Revision
	// navigationProjection retains only deep-cloned input and derived maps. A
	// value copy is enough to bind this request to the exact core selected above.
	return versioned, s.core.projection, false, nil
}

// maxNavigationAliasHops bounds the parent walk, matching the tree's own
// nesting depth limit.
const maxNavigationAliasHops = 32

// navigationAliasChain is the ancestry of a ref that is not an indexed row.
type navigationAliasChain struct {
	// kind is the ref's relation to its row: "subagent", "fork", or an
	// equivalent current identity of the same top-level "session".
	kind string
	// ancestors are the ref's ancestors, nearest first.
	ancestors []string
	// remote resolves the whole ancestry at its source, in one location read.
	remote bool
}

// subagentChain walks the resolver from ref, ending where it has no further
// hop or a hop repeats. Without a resolver the chain is empty.
func (s *NavigationService) subagentChain(ctx context.Context, ref string) (*navigationAliasChain, error) {
	ctx, cancel := context.WithTimeout(ctx, s.buildTimeout)
	defer cancel()
	parsed, err := navigationRef(ref)
	chain := &navigationAliasChain{remote: err == nil && parsed.SourceID != appwire.LocalSourceID}
	seen := map[string]bool{ref: true}
	for current := ref; s.subagentParent != nil && len(chain.ancestors) < maxNavigationAliasHops; {
		next, kind, err := s.subagentParent(ctx, current)
		if err != nil {
			return nil, err
		}
		if next == "" {
			break
		}
		parsed, err := navigationRef(next)
		if err != nil || seen[parsed.String()] {
			break
		}
		if len(chain.ancestors) == 0 {
			chain.kind = kind
		}
		current = parsed.String()
		seen[current] = true
		chain.ancestors = append(chain.ancestors, current)
		if chain.remote {
			break
		}
		// An indexed ancestor already carries its top-level placement.
		// Do not read past it.
		s.mu.Lock()
		_, indexed := s.core.projection.locations[current]
		s.mu.Unlock()
		if indexed {
			break
		}
	}
	return chain, nil
}

// rememberAliasServedLocked records what a non-row location read was answered
// with. The memory is bounded; on overflow it starts over.
func (s *NavigationService) rememberAliasServedLocked(key navigationResourceKey, served navigationAliasServed) {
	if len(s.aliasServed) >= maxNavigationAliasServed {
		for _, forgotten := range s.aliasServed {
			s.aliasServedFloor = max(s.aliasServedFloor, forgotten.revision)
		}
		clear(s.aliasServed)
	}
	s.aliasServed[key] = served
}

// goneRevisionLocked is the revision of a gone answer for a location that is
// not a present row. It stays above any alias revision served for the key, and
// stays put while the answer stays gone.
func (s *NavigationService) goneRevisionLocked(key navigationResourceKey, tombstoneRevision uint64) uint64 {
	effectiveTombstone := max(tombstoneRevision, s.absentLocationFloor)
	served, ok := s.aliasServed[key]
	if !ok && s.aliasServedFloor > effectiveTombstone {
		// The key's history was forgotten: stay above everything forgotten.
		served = navigationAliasServed{revision: s.aliasServedFloor}
	} else if !ok || served.revision < effectiveTombstone {
		return effectiveTombstone
	}
	if served.gone {
		return served.revision
	}
	served.revision, served.gone = served.revision+1, true
	s.rememberAliasServedLocked(key, served)
	return served.revision
}

// aliasProjectionLocked answers a location read for a ref that is not an
// indexed row by routing it through its top-level row. It returns a projection
// copy that serves the alias for that ref, and the alias's revision.
//
// The content is the top-level row's own indexed location plus the ref's
// identity, so it comes entirely from the selected core. The revision is the
// top-level location's revision plus the ref's own tombstone revision, raised
// where needed to stay above what the key was last answered with: it moves
// when the top-level location moves and never backward. Commit gives a row that
// appears later a revision above the alias it replaces (see aliasFloor).
func (s *NavigationService) aliasProjectionLocked(key navigationResourceKey, tombstoneRevision uint64, chain *navigationAliasChain) (navigationProjection, uint64, bool) {
	if chain == nil {
		return navigationProjection{}, 0, false
	}
	projection := s.core.projection
	for _, hop := range chain.ancestors {
		ancestor, indexed := projection.locations[hop]
		if !indexed {
			continue
		}
		root, ok := projection.locations[ancestor.TopLevelRef]
		rootState := s.resources[navigationResourceKey{Kind: navigationResourceLocation, ID: ancestor.TopLevelRef}]
		if !ok || !rootState.Present {
			return navigationProjection{}, 0, false
		}
		alias, ok := navigationAliasLocation(key.ID, chain.kind, root)
		if !ok {
			return navigationProjection{}, 0, false
		}
		var revision uint64
		if served, seen := s.aliasServed[key]; seen && !served.gone && served.topLevelRef == root.TopLevelRef && served.rootRevision == rootState.Revision {
			// A steady alias keeps its served revision even as unrelated absent
			// locations raise absentLocationFloor.
			revision = served.revision
		} else {
			revision = tombstoneRevision + rootState.Revision
			floor := max(s.aliasServedFloor, s.absentLocationFloor)
			if floor >= revision {
				revision = floor + 1
			}
			if seen && revision <= served.revision {
				revision = served.revision + 1
			}
		}
		s.rememberAliasServedLocked(key, navigationAliasServed{
			revision:     revision,
			topLevelRef:  root.TopLevelRef,
			rootRevision: rootState.Revision,
		})
		projection.alias = &alias
		return projection, revision, true
	}
	return navigationProjection{}, 0, false
}

// readV3 captures one authoritative projection and reconciles it against an
// exact retained base. A history miss is deliberately a normal full snapshot;
// it is never reported as a transport error. A delta the service cannot build
// is served the same way, with the reason on DeltaFallback for the caller to
// log, because the snapshot has already passed full validation.
func (s *NavigationService) readV3(ctx context.Context, key navigationResourceKey, base *appwire.NavigationReadBase) (navigationReadResult, error) {
	_, versioned, projection, err := s.versionedCore(ctx, key)
	if err != nil {
		missing, ok := errors.AsType[navigationNotFoundError](err)
		if !ok {
			return navigationReadResult{}, err
		}
		navigationReadV3MissingCaptured()
		if !missing.known {
			return navigationReadResult{}, err
		}
		generation, revision := missing.generation, missing.revision
		etag := navigationETag(key, generation, revision)
		if base != nil && base.GenerationID == generation && base.Revision == revision && base.ETag == etag {
			return navigationReadResult{Response: appwire.NavigationReadResponse{Status: "not_modified", GenerationID: generation, Revision: revision, ETag: etag}}, nil
		}
		return navigationReadResult{Response: appwire.NavigationReadResponse{Status: "gone", GenerationID: generation, Revision: revision, ETag: etag}}, nil
	}
	generation, revision := versioned.Generation, versioned.Revision
	etag := navigationETag(key, generation, revision)
	if base != nil && base.GenerationID == generation && base.Revision == revision && base.ETag == etag {
		return navigationReadResult{Response: appwire.NavigationReadResponse{Status: "not_modified", GenerationID: generation, Revision: revision, ETag: etag}}, nil
	}
	object, _, err := projection.Resource(versioned)
	if err != nil {
		return navigationReadResult{}, err
	}
	view := versioned.View()
	response := appwire.NavigationReadResponse{Status: "ok", GenerationID: generation, Revision: revision, ETag: etag}
	limit := navigationV3ResponseLimit(versioned.Kind)
	snapshot, snapshotData, err := fitNavigationV3Snapshot(versioned, object, response, limit)
	if err != nil {
		return navigationReadResult{}, err
	}
	currentBase := appwire.NavigationReadBase{GenerationID: generation, Revision: revision, ETag: etag}
	var deltaFallback error
	if base != nil {
		if previous, ok := s.history.Lookup(view, *base); ok {
			deltaResponse, fits, deltaErr := navigationDeltaResponse(view, *base, currentBase, previous, snapshot, response, limit)
			switch {
			case deltaErr != nil:
				deltaFallback = deltaErr
			case fits:
				_ = s.history.Remember(view, currentBase, &snapshot)
				return navigationReadResult{Response: deltaResponse}, nil
			}
		}
	}
	response.Representation = appwire.NavigationRepresentationSnapshot
	response.Data = snapshotData
	_ = s.history.Remember(view, currentBase, &snapshot)
	return navigationReadResult{Response: response, DeltaFallback: deltaFallback}, nil
}

// navigationDeltaResponse builds the delta representation of snapshot against
// a retained base. It reports fits=false when the encoded delta exceeds the
// response budget and an error when the delta machinery rejects its own
// output; in both cases the caller still holds a validated snapshot to serve.
func navigationDeltaResponse(
	view navigationResourceKey,
	base, currentBase appwire.NavigationReadBase,
	previous, snapshot hubapi.NavigationSnapshot,
	response appwire.NavigationReadResponse,
	limit int,
) (appwire.NavigationReadResponse, bool, error) {
	delta, err := diffNavigationSnapshots(view, base, currentBase, previous, snapshot)
	if err != nil {
		return appwire.NavigationReadResponse{}, false, err
	}
	response.Representation = appwire.NavigationRepresentationDelta
	response.Base = &base
	response.Data, err = json.Marshal(delta)
	if err != nil {
		return appwire.NavigationReadResponse{}, false, err
	}
	fits, err := navigationV3ResponseFits(response, limit)
	if err != nil {
		return appwire.NavigationReadResponse{}, false, err
	}
	return response, fits, nil
}

// Refresh always requests a new source capture, but all concurrent callers join
// its service-owned flight. Caller cancellation stops only that caller's wait.
//
// A deadline is deferrable only when an invalidation is still armed: the
// durable decision that caused it is followed by a rebuild, so Refresh returns
// the live generation with Deferred set and no error rather than failing the
// mutation. The claim is that a rebuild is armed, not that it will succeed:
// the scheduler retries a persistently failing build. Every other failure
// (sequence exhaustion, invalid generation, missing source, cancellation) can
// never publish a later receipt and stays an error.
func (s *NavigationService) Refresh(ctx context.Context, hint navigationChangeHint) (hubapi.NavigationMutation, error) {
	if s.sequenceAtSafeLimit() {
		return hubapi.NavigationMutation{}, errors.New("navigation sequence exceeds JavaScript safe integer")
	}
	ticket := &navigationRefreshTicket{done: make(chan struct{})}
	_, err := s.ensureSnapshot(ctx, true, []navigationChangeHint{hint}, ticket)
	var mutation hubapi.NavigationMutation
	if err == nil {
		select {
		case <-ctx.Done():
			err = navigationUnavailable(ctx.Err())
		case <-ticket.done:
			mutation, err = ticket.outcome, ticket.err
		}
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && s.invalidationPending() {
			mutation = s.EmptyMutation()
			mutation.Deferred = true
			return mutation, nil
		}
		return hubapi.NavigationMutation{}, err
	}
	return mutation, nil
}

// PublicationReady is the sole notification that committed invalidations are
// available. The coalesced signal is level-like: DrainPublications clears it
// atomically with the FIFO, so a concurrent commit cannot be missed.
func (s *NavigationService) PublicationReady() <-chan struct{} {
	return s.publicationReady
}

// DrainPublications transfers publication authority to Task 7 without starting
// a build. Every committed payload is returned FIFO exactly once.
func (s *NavigationService) DrainPublications() []appwire.NavigationInvalidatedPayload {
	navigationBeforePublicationDrainLock()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := append([]appwire.NavigationInvalidatedPayload(nil), s.publications...)
	s.publications = nil
	select {
	case <-s.publicationReady:
	default:
	}
	return out
}

func (s *NavigationService) sequenceAtSafeLimit() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sequence >= maxNavigationSafeInteger
}

func (s *NavigationService) ensureSnapshot(ctx context.Context, force bool, hints []navigationChangeHint, tickets ...*navigationRefreshTicket) (*navigationBuildFlight, error) {
	if ctx == nil {
		return nil, errors.New("navigation: nil context")
	}
	if err := s.generationError(); err != nil {
		return nil, err
	}
	if s.source == nil {
		return nil, errors.New("navigation source is unavailable")
	}
	revision := s.source.Revision() // external call: never under s.mu
	s.mu.Lock()
	if s.lifecycleStopped {
		s.mu.Unlock()
		return nil, navigationUnavailable(context.Canceled)
	}
	if !force && s.core != nil && s.core.source == revision && s.core.epoch == s.epoch {
		flight := &navigationBuildFlight{changes: map[navigationResourceKey]bool{}, id: s.buildID, done: closedNavigationDone()}
		s.mu.Unlock()
		return flight, nil
	}
	if flight := s.flight; flight != nil && !flight.finalized {
		if len(tickets) != 0 {
			flight.tickets = append(flight.tickets, tickets[0])
			navigationRefreshTicketAttached(s, flight)
		}
		if force && len(hints) != 0 {
			flight.hint = mergeNavigationChangeHints(flight.hint, hints[0])
			flight.mutated = true
		}
		s.mu.Unlock()
		return s.waitFlight(ctx, flight)
	}
	flight := &navigationBuildFlight{done: make(chan struct{})}
	if len(tickets) != 0 {
		flight.tickets = append(flight.tickets, tickets[0])
		navigationRefreshTicketAttached(s, flight)
	}
	if force && len(hints) != 0 {
		flight.hint, flight.mutated = hints[0], true
	}
	s.flight = flight
	buildCtx, cancel := context.WithTimeout(s.lifecycleCtx, s.buildTimeout)
	s.lifecycleWG.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.lifecycleWG.Done()
		defer cancel()
		s.buildSnapshot(buildCtx, revision, flight)
	}()
	return s.waitFlight(ctx, flight)
}

func mergeNavigationChangeHints(a, b navigationChangeHint) navigationChangeHint {
	a.Projects = append(a.Projects, b.Projects...)
	a.Sources = a.Sources || b.Sources
	a.Time = a.Time || b.Time
	a.AllLoadedProjects = a.AllLoadedProjects || b.AllLoadedProjects
	a.SessionArchive = a.SessionArchive || b.SessionArchive
	return a
}

func closedNavigationDone() chan struct{} {
	done := make(chan struct{})
	close(done)
	return done
}

func (s *NavigationService) waitFlight(ctx context.Context, flight *navigationBuildFlight) (*navigationBuildFlight, error) {
	select {
	case <-ctx.Done():
		return nil, navigationUnavailable(ctx.Err())
	case <-flight.done:
		// A caller canceled by the time the flight settled must observe its own
		// cancellation, not the flight's success. When cancellation lands at the
		// commit cutoff both arms above are ready, so the select is a coin flip;
		// re-check to keep "canceled caller" deterministic.
		if err := ctx.Err(); err != nil {
			return nil, navigationUnavailable(err)
		}
		return flight, flight.err
	}
}

func (s *NavigationService) generationError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.genErr
}

func (s *NavigationService) stopLifecycle() {
	s.mu.Lock()
	if !s.lifecycleStopped {
		s.lifecycleStopped = true
		s.lifecycleCancel()
	}
	s.mu.Unlock()
	s.lifecycleWG.Wait()
}

func (s *NavigationService) buildSnapshot(ctx context.Context, expected navigationSourceRevision, flight *navigationBuildFlight) {
	defer func() {
		s.mu.Lock()
		if flight.err != nil {
			s.completeRefreshTicketsLocked(flight, hubapi.NavigationMutation{}, flight.err)
		}
		if s.flight == flight {
			s.flight = nil
		}
		close(flight.done)
		s.mu.Unlock()
	}()
	started := time.Now()
	stats := navigationBuildStats{phase: "capture"}
	defer func() {
		if flight.err == nil {
			return
		}
		stats.Total = time.Since(started)
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			s.statsLog.timedOut(stats)
		case ctx.Err() == nil:
			// A canceled build is the service stopping; any other failure
			// leaves the navigation surface stale, so the log must say why.
			s.statsLog.failed(stats, flight.err)
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			flight.err = navigationUnavailable(err)
			return
		}
		s.mu.Lock()
		epoch := s.epoch
		generation := s.generation
		s.mu.Unlock()
		stats.phase = "capture"
		snapshot, err := s.source.Capture(ctx, generation, s.now())
		if err == nil {
			restarts := stats.Restarts
			stats = snapshot.Stats
			stats.Restarts = restarts
		}
		if err != nil {
			if ctx.Err() != nil {
				flight.err = navigationUnavailable(ctx.Err())
			} else {
				flight.err = err
			}
			return
		}
		inputs := snapshot.Inputs
		inputs.GenerationID = generation
		inputs.Revision = 0 // semantic fingerprints never include transport revision.
		stats.phase = "projection"
		phaseStart := time.Now()
		projection, err := buildNavigationServiceProjectionContext(ctx, inputs)
		stats.Projection = time.Since(phaseStart)
		if err != nil {
			if ctx.Err() != nil {
				flight.err = navigationUnavailable(ctx.Err())
			} else {
				flight.err = err
			}
			return
		}
		stats.phase = "fingerprints"
		phaseStart = time.Now()
		fingerprints, dependencies, err := navigationLogicalFingerprintsContext(ctx, projection)
		stats.Fingerprints = time.Since(phaseStart)
		stats.Resources = len(fingerprints)
		if err != nil {
			if ctx.Err() != nil {
				flight.err = navigationUnavailable(ctx.Err())
			} else {
				flight.err = err
			}
			return
		}
		// Compare immediately before publication. Any source/Invalidate movement
		// rejects this full build and retries; publication never mixes a newer core
		// with an older resource version.
		after := s.source.Revision() // external call: never under s.mu
		s.mu.Lock()
		stale := ctx.Err() != nil || s.epoch != epoch || after != expected
		if stale {
			// An invalidation that lands mid-build would otherwise be
			// dropped: the retry commits fresh state as an ordinary
			// (non-mutating) read, discarding the observed changes, and a
			// later forced refresh finds nothing further and clears the
			// pending hint with no publication ever reaching clients.
			// Adopting the armed hint makes this build's commit publish
			// the change it already observed. The hint stays armed for
			// anything landing after this point, and a failed retry leaves
			// the scheduler's normal pacing untouched.
			if s.pendingInvalidation {
				flight.hint = mergeNavigationChangeHints(flight.hint, s.pendingHint)
				flight.mutated = true
			}
			s.mu.Unlock()
			expected = after
			if ctx.Err() == nil {
				stats.Restarts++
			}
			continue
		}
		// A non-forced recovery capture can be the first successful build
		// after a forced receipt refresh timed out. Adopt the armed
		// invalidation for this capture; otherwise the change advances
		// without a publication and the later forced refresh finds no
		// changes and clears the invalidation silently. Mark the flight
		// mutating only when the capture observed a change, so a no-op
		// recovery does not wake the scheduler for nothing. The commit below
		// consumes the invalidation it publishes, so the retry does not
		// republish a newer source change as a second receipt.
		adoptPending := !flight.mutated && s.pendingInvalidation
		adoptedEpoch := s.pendingEpoch
		if adoptPending {
			flight.hint = mergeNavigationChangeHints(flight.hint, s.pendingHint)
		}
		stats.phase = "next_states"
		phaseStart = time.Now()
		changes, states, err := navigationNextStatesContext(ctx, s.resources, fingerprints, dependencies, projection.locations, s.aliasServed, max(s.aliasServedFloor, s.absentLocationFloor))
		stats.NextStates = time.Since(phaseStart)
		if err != nil {
			s.mu.Unlock()
			if ctx.Err() != nil {
				flight.err = navigationUnavailable(ctx.Err())
			} else {
				flight.err = err
			}
			return
		}
		if adoptPending && len(changes) != 0 {
			flight.mutated = true
		}
		navigationBeforeSnapshotCommit(ctx)
		// This is the publication linearization point. State transition work
		// above is detached; after this check every resources/core/sequence/FIFO
		// mutation occurs atomically under s.mu.
		if err := ctx.Err(); err != nil {
			s.mu.Unlock()
			flight.err = navigationUnavailable(err)
			return
		}
		s.resources = states
		for key := range s.aliasServed {
			if states[key].Present {
				delete(s.aliasServed, key)
			}
		}
		s.buildID++
		flight.id = s.buildID
		flight.changes = changes
		s.core = &navigationCoreSnapshot{projection: projection, source: after, epoch: epoch, nextBoundary: snapshot.NextBoundary}
		s.coreBuilds++
		if flight.mutated {
			stats.phase = "commit"
			flight.mutation, err = s.commitTargetsLocked(changes, flight.hint)
			if err != nil {
				s.mu.Unlock()
				flight.err = err
				return
			}
			if len(flight.mutation.Targets) != 0 {
				s.publications = append(s.publications, appwire.NavigationInvalidatedPayload{
					GenerationID: flight.mutation.GenerationID,
					Sequence:     s.sequence,
					Targets:      append([]appwire.NavigationInvalidationTarget(nil), flight.mutation.Targets...),
				})
				// publicationReady is a nonblocking level token. Installing it in
				// the same critical section as the FIFO append prevents a drain
				// from observing the payload between append and token creation.
				select {
				case s.publicationReady <- struct{}{}:
				default:
				}
				navigationPublicationCommittedLocked(s)
			}
			if adoptPending && s.pendingEpoch == adoptedEpoch {
				s.pendingHint = navigationChangeHint{}
				s.pendingInvalidation = false
				s.nextAttemptAt = time.Time{}
				navigationPendingCleared()
			}
			s.completeRefreshTicketsLocked(flight, flight.mutation, nil)
		}
		// Release dependency slices from absent tombstones and cap absent
		// location tombstones after commitTargetsLocked has read departing deps.
		s.compactAbsentResourcesLocked()
		flight.finalized = true
		woke := flight.mutated
		s.mu.Unlock()
		stats.Total = time.Since(started)
		s.statsLog.completed(stats, s.now())
		// Commit owns the scheduler wake, including canceled-waiter builds.
		if woke {
			select {
			case s.wake <- struct{}{}:
			default:
			}
		}
		return
	}
}

func (s *NavigationService) compactAbsentResourcesLocked() {
	var absentLocations []navigationResourceKey
	for key, state := range s.resources {
		if state.Present {
			continue
		}
		if state.Dependencies != nil {
			state.Dependencies = nil
			s.resources[key] = state
		}
		if key.Kind == navigationResourceLocation {
			absentLocations = append(absentLocations, key)
		}
	}
	if len(absentLocations) <= maxNavigationAbsentLocations {
		return
	}
	slices.SortFunc(absentLocations, func(a, b navigationResourceKey) int {
		if c := cmp.Compare(s.resources[a].Revision, s.resources[b].Revision); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	excess := len(absentLocations) - maxNavigationAbsentLocations
	for _, key := range absentLocations[:excess] {
		s.absentLocationFloor = max(s.absentLocationFloor, s.resources[key].Revision)
		delete(s.resources, key)
	}
}

func (s *NavigationService) completeRefreshTicketsLocked(flight *navigationBuildFlight, outcome hubapi.NavigationMutation, err error) {
	for _, ticket := range flight.tickets {
		if ticket.completed {
			continue
		}
		ticket.outcome, ticket.err, ticket.completed = outcome, err, true
		close(ticket.done)
	}
}

// aliasFloor is the highest revision a location read could have been answered
// with while the key was not a present row: what the alias or gone answer last
// used, or the top-level row's previous revision on top of the key's tombstone.
// A row that appears must start above it.
func aliasFloor(previous map[navigationResourceKey]navigationResourceState, served map[navigationResourceKey]navigationAliasServed, floorAll uint64, locations map[string]hubapi.NavigationSessionLocation, key navigationResourceKey) uint64 {
	if key.Kind != navigationResourceLocation {
		return 0
	}
	floor := previous[key].Revision
	if location, ok := locations[key.ID]; ok && !location.TopLevel {
		floor += previous[navigationResourceKey{Kind: navigationResourceLocation, ID: location.TopLevelRef}].Revision
	}
	return max(floor, served[key].revision, floorAll)
}

func navigationNextStatesContext(ctx context.Context, previous map[navigationResourceKey]navigationResourceState, fingerprints map[navigationResourceKey]navigationFingerprint, dependencies map[navigationResourceKey][]navigationResourceKey, locations map[string]hubapi.NavigationSessionLocation, served map[navigationResourceKey]navigationAliasServed, floorAll uint64) (map[navigationResourceKey]bool, map[navigationResourceKey]navigationResourceState, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	next := make(map[navigationResourceKey]navigationResourceState, len(previous)+len(fingerprints))
	changes := make(map[navigationResourceKey]bool)
	keys := make(map[navigationResourceKey]bool, len(previous)+len(fingerprints))
	for key := range previous {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		keys[key] = true
	}
	for key := range fingerprints {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		keys[key] = true
	}
	for key := range keys {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		old, existed := previous[key]
		fingerprint, present := fingerprints[key]
		if !existed {
			next[key] = navigationResourceState{Revision: 1 + aliasFloor(previous, served, floorAll, locations, key), Fingerprint: fingerprint, Present: present, Dependencies: cloneNavigationDependencies(dependencies[key])}
			changes[key] = true
			continue
		}
		changed := old.Present != present || (present && old.Fingerprint != fingerprint)
		if changed {
			if old.Revision >= maxNavigationSafeInteger {
				return nil, nil, errors.New("navigation resource revision exceeds JavaScript safe integer")
			}
			old.Revision++
			if present && !old.Present {
				old.Revision = max(old.Revision, 1+aliasFloor(previous, served, floorAll, locations, key))
			}
			changes[key] = true
		}
		if present {
			old.Fingerprint = fingerprint
			old.Dependencies = cloneNavigationDependencies(dependencies[key])
		}
		old.Present = present
		next[key] = old
	}
	return changes, next, nil
}

func cloneNavigationDependencies(in []navigationResourceKey) []navigationResourceKey {
	return append([]navigationResourceKey(nil), in...)
}

func navigationLogicalFingerprintsWithContext(ctx context.Context, projection navigationProjection) (map[navigationResourceKey]navigationFingerprint, map[navigationResourceKey][]navigationResourceKey, error) {
	catalogOrder := navigationCatalogOrder()
	capacity := len(projection.locations) + len(projection.projects) + len(projection.pinSections) + len(catalogOrder) + 4
	fingerprints := make(map[navigationResourceKey]navigationFingerprint, capacity)
	dependencies := make(map[navigationResourceKey][]navigationResourceKey, capacity)
	// Pack each resource's single semantic dependency into one backing slice
	// (3-index sub-slices) to avoid one heap allocation per resource.
	depBacking := make([]navigationResourceKey, 0, capacity)
	encoder := acquireNavigationFingerprintEncoder()
	defer releaseNavigationFingerprintEncoder(encoder)
	put := func(key navigationResourceKey, encode func() error, dep navigationResourceKey) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		encoder.reset()
		if err := encode(); err != nil {
			return err
		}
		key = key.Semantic()
		fingerprints[key] = encoder.finish()
		if err := ctx.Err(); err != nil {
			return err
		}
		index := len(depBacking)
		depBacking = append(depBacking, dep.Semantic())
		dependencies[key] = depBacking[index : index+1 : index+1]
		return nil
	}
	manifestResource, _, err := projection.Resource(navigationResourceKey{Kind: navigationResourceManifest})
	if err != nil {
		return nil, nil, err
	}
	manifest, ok := manifestResource.(hubapi.NavigationManifest)
	if !ok {
		return nil, nil, fmt.Errorf("unexpected navigation manifest type %T", manifestResource)
	}
	manifestKey := navigationResourceKey{Kind: navigationResourceManifest}
	if err := put(manifestKey, func() error { return encoder.writeManifest(ctx, manifest) }, manifestKey); err != nil {
		return nil, nil, err
	}
	liveKey := navigationResourceKey{Kind: navigationResourceLive}
	if err := put(liveKey, func() error { return encoder.writeTreeNodeSummaries(ctx, projection, projection.live) }, liveKey); err != nil {
		return nil, nil, err
	}
	needsYouKey := navigationResourceKey{Kind: navigationResourceNeedsYou}
	if err := put(needsYouKey, func() error { return encoder.writeTreeNodeSummaries(ctx, projection, projection.needsYou) }, needsYouKey); err != nil {
		return nil, nil, err
	}
	pinCatalog := make([]hubapi.NavigationPinSectionDescriptor, 0, len(projection.pinSections))
	for _, section := range projection.pinSections {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		pinCatalog = append(pinCatalog, hubapi.NavigationPinSectionDescriptor{ID: section.id, Name: section.name, Count: section.memberCount})
		key := navigationResourceKey{Kind: navigationResourcePinSection, SectionID: section.id}
		if err := put(key, func() error { return encoder.writeTreeNodeSummaries(ctx, projection, section.rows) }, key); err != nil {
			return nil, nil, err
		}
	}
	pinCatalogKey := navigationResourceKey{Kind: navigationResourcePinCatalog}
	if err := put(pinCatalogKey, func() error { return encoder.writePinSectionDescriptors(ctx, pinCatalog) }, pinCatalogKey); err != nil {
		return nil, nil, err
	}
	catalogSummaries := make(map[navigationResourceKind][]hubapi.NavigationProjectSummary, len(catalogOrder))
	for _, kind := range catalogOrder {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		projects := projection.catalogs[kind]
		logical := make([]hubapi.NavigationProjectSummary, 0, len(projects))
		for _, project := range projects {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			logical = append(logical, projection.projectSummary(project))
		}
		catalogSummaries[kind] = logical
		key := navigationResourceKey{Kind: kind}
		if err := put(key, func() error { return encoder.writeProjectSummaries(ctx, logical) }, key); err != nil {
			return nil, nil, err
		}
	}
	// One revision governs a project key across its catalogs, as one governs
	// every page: a read by key alone and a read naming a catalog are views
	// of one resource (Semantic drops the catalog), so a client fencing on
	// an invalidation target's revision sees the revision it reads. Its
	// fingerprint covers each catalog's project with the key, in catalog
	// order.
	type projectEntry struct {
		catalog navigationResourceKind
		summary hubapi.NavigationProjectSummary
		current []hubcore.TreeNode
		recent  []hubcore.TreeNode
	}
	byKey := make(map[string][]projectEntry, len(projection.projects))
	for _, catalog := range catalogOrder {
		summaries := catalogSummaries[catalog]
		for index, project := range projection.catalogs[catalog] {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			// A project resource serves no archived rows (evener/archived/list does),
			// so they are not part of its fingerprint; their count is, in the summary.
			current, _ := project.TierRows("current")
			recent, _ := project.TierRows("recent")
			byKey[project.Key] = append(byKey[project.Key], projectEntry{
				catalog: catalog,
				summary: summaries[index],
				current: current,
				recent:  recent,
			})
		}
	}
	for projectKey, entries := range byKey {
		key := navigationResourceKey{Kind: navigationResourceProject, ProjectKey: projectKey}
		if err := put(key, func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			encoder.writeSliceHeader(len(entries))
			for index := range entries {
				entry := entries[index]
				if err := encoder.writeProjectLogicalNodes(ctx, projection, entry.catalog, entry.summary, entry.current, entry.recent); err != nil {
					return err
				}
			}
			return nil
		}, key); err != nil {
			return nil, nil, err
		}
	}
	for ref, location := range projection.locations {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		key := navigationResourceKey{Kind: navigationResourceLocation, ID: ref}
		var dep navigationResourceKey
		if location.ProjectKey != "" {
			dep = navigationResourceKey{Kind: navigationResourceProject, ProjectKey: location.ProjectKey}
		} else if location.Tier == "live" || location.Tier == "needs_you" {
			dep = navigationResourceKey{Kind: navigationResourceKind(location.Tier)}
		}
		if err := put(key, func() error { return encoder.writeSessionLocation(ctx, location) }, dep); err != nil {
			return nil, nil, err
		}
	}
	return fingerprints, dependencies, nil
}

// navigationLogicalFingerprintsContext keeps a canceled build from publishing
// after expensive complete-resource traversal.
func navigationLogicalFingerprintsContext(ctx context.Context, projection navigationProjection) (map[navigationResourceKey]navigationFingerprint, map[navigationResourceKey][]navigationResourceKey, error) {
	return navigationLogicalFingerprintsWithContext(ctx, projection)
}

func navigationLogicalNodesContext(ctx context.Context, projection navigationProjection, rows []hubcore.TreeNode) (hubapi.NavigationArray[hubapi.NavigationSessionSummary], error) {
	out := make(hubapi.NavigationArray[hubapi.NavigationSessionSummary], len(rows))
	for index, row := range rows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var err error
		out[index], err = navigationLogicalNodeContext(ctx, projection, row)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func navigationLogicalNodeContext(ctx context.Context, projection navigationProjection, row hubcore.TreeNode) (hubapi.NavigationSessionSummary, error) {
	if err := ctx.Err(); err != nil {
		return hubapi.NavigationSessionSummary{}, err
	}
	summary := navigationProjector{projection: projection}.projectShallow(row)
	children, err := navigationLogicalNodesContext(ctx, projection, row.Children)
	if err != nil {
		return hubapi.NavigationSessionSummary{}, err
	}
	summary.Children = children
	return summary, nil
}

const (
	navigationFingerprintStringChunkSize = 4 << 10
	navigationFingerprintBufferSize      = 4 << 10
)

var (
	navigationTimeType             = reflect.TypeFor[time.Time]()
	navigationFingerprintEncoders  = sync.Pool{New: func() any { return newNavigationFingerprintEncoder() }}
)

// navigationFingerprintEncoder writes the canonical structural fingerprint into
// a reusable buffer backed by a single SHA-256 hasher. Concrete navigation types
// bypass reflection entirely; arbitrary shapes fall back to reflect using the
// same buffered writer and tag stream.
type navigationFingerprintEncoder struct {
	digest  hash.Hash
	buf     []byte
	timeBuf []byte
	sum     navigationFingerprint
}

func newNavigationFingerprintEncoder() *navigationFingerprintEncoder {
	return &navigationFingerprintEncoder{
		digest:  sha256.New(),
		buf:     make([]byte, 0, navigationFingerprintBufferSize),
		timeBuf: make([]byte, 0, 64),
	}
}

func acquireNavigationFingerprintEncoder() *navigationFingerprintEncoder {
	enc := navigationFingerprintEncoders.Get().(*navigationFingerprintEncoder)
	enc.reset()
	return enc
}

func releaseNavigationFingerprintEncoder(enc *navigationFingerprintEncoder) {
	enc.reset()
	navigationFingerprintEncoders.Put(enc)
}

func (e *navigationFingerprintEncoder) reset() {
	e.digest.Reset()
	e.buf = e.buf[:0]
}

func (e *navigationFingerprintEncoder) flush() {
	if len(e.buf) > 0 {
		_, _ = e.digest.Write(e.buf)
		e.buf = e.buf[:0]
	}
}

func (e *navigationFingerprintEncoder) finish() navigationFingerprint {
	e.flush()
	e.digest.Sum(e.sum[:0])
	return e.sum
}

func (e *navigationFingerprintEncoder) ensure(n int) {
	if cap(e.buf)-len(e.buf) < n {
		e.flush()
	}
}

func (e *navigationFingerprintEncoder) writeByte(value byte) {
	if len(e.buf) == cap(e.buf) {
		e.flush()
	}
	e.buf = append(e.buf, value)
}

func (e *navigationFingerprintEncoder) writeBool(value bool) {
	e.ensure(2)
	if value {
		e.buf = append(e.buf, 'b', '1')
		return
	}
	e.buf = append(e.buf, 'b', '0')
}

func (e *navigationFingerprintEncoder) writeInt(value int) {
	e.ensure(1 + binary.MaxVarintLen64)
	e.buf = append(e.buf, 'n')
	e.buf = binary.AppendUvarint(e.buf, uint64(value))
}

func (e *navigationFingerprintEncoder) writeUint64(value uint64) {
	e.ensure(1 + binary.MaxVarintLen64)
	e.buf = append(e.buf, 'u')
	e.buf = binary.AppendUvarint(e.buf, value)
}

func (e *navigationFingerprintEncoder) writeUintRaw(value uint64) {
	e.ensure(binary.MaxVarintLen64)
	e.buf = binary.AppendUvarint(e.buf, value)
}

func (e *navigationFingerprintEncoder) writeStructHeader(fieldCount uint64) {
	e.ensure(1 + binary.MaxVarintLen64)
	e.buf = append(e.buf, 's')
	e.buf = binary.AppendUvarint(e.buf, fieldCount)
}

func (e *navigationFingerprintEncoder) writeSliceHeader(length int) {
	e.ensure(1 + binary.MaxVarintLen64)
	e.buf = append(e.buf, 'a')
	e.buf = binary.AppendUvarint(e.buf, uint64(length))
}

func (e *navigationFingerprintEncoder) writeString(ctx context.Context, value string) error {
	e.writeByte('q')
	return e.writeStringContents(ctx, value)
}

func (e *navigationFingerprintEncoder) writeStringContents(ctx context.Context, value string) error {
	e.writeUintRaw(uint64(len(value)))
	for offset := 0; offset < len(value); offset += navigationFingerprintStringChunkSize {
		end := min(offset+navigationFingerprintStringChunkSize, len(value))
		chunk := value[offset:end]
		if err := navigationFingerprintStringChunkContext(ctx, chunk); err != nil {
			return err
		}
		if len(e.buf)+len(chunk) > cap(e.buf) {
			e.flush()
		}
		e.buf = append(e.buf, chunk...)
	}
	return ctx.Err()
}

func (e *navigationFingerprintEncoder) writeTime(ctx context.Context, value time.Time) error {
	e.writeByte('t')
	var err error
	e.timeBuf, err = value.AppendText(e.timeBuf[:0])
	if err != nil {
		return fmt.Errorf("fingerprint navigation time: %w", err)
	}
	e.writeUintRaw(uint64(len(e.timeBuf)))
	if len(e.buf)+len(e.timeBuf) > cap(e.buf) {
		e.flush()
	}
	e.buf = append(e.buf, e.timeBuf...)
	return ctx.Err()
}

func (e *navigationFingerprintEncoder) writeTimePtr(ctx context.Context, value *time.Time) error {
	e.writeByte('p')
	if value == nil {
		e.writeByte('0')
		return nil
	}
	e.writeByte('1')
	return e.writeTime(ctx, *value)
}

func (e *navigationFingerprintEncoder) writeStringSlice(ctx context.Context, values []string) error {
	e.writeSliceHeader(len(values))
	for _, value := range values {
		if err := e.writeString(ctx, value); err != nil {
			return err
		}
	}
	return nil
}

func (e *navigationFingerprintEncoder) writeSource(ctx context.Context, value hubapi.Source) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.writeStructHeader(5)
	if err := e.writeString(ctx, value.ID); err != nil {
		return err
	}
	if err := e.writeString(ctx, value.Label); err != nil {
		return err
	}
	if err := e.writeString(ctx, value.Kind); err != nil {
		return err
	}
	e.writeBool(value.Online)
	e.writeBool(value.ThreadStartIdempotency)
	return nil
}

func (e *navigationFingerprintEncoder) writeAttentionSummary(ctx context.Context, value hubapi.AttentionSummary) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.writeStructHeader(4)
	e.writeInt(value.NeedsYou)
	e.writeInt(value.Error)
	e.writeInt(value.Working)
	e.writeInt(value.Waiting)
	return nil
}

func (e *navigationFingerprintEncoder) writeResourceDescriptor(value hubapi.NavigationResourceDescriptor) {
	e.writeStructHeader(1)
	e.writeInt(value.Count)
}

func (e *navigationFingerprintEncoder) writeNavigationSections(value hubapi.NavigationSections) {
	e.writeStructHeader(3)
	e.writeResourceDescriptor(value.Live)
	e.writeResourceDescriptor(value.NeedsYou)
	e.writeResourceDescriptor(value.PinSections)
}

func (e *navigationFingerprintEncoder) writeNavigationCatalogs(value hubapi.NavigationCatalogs) {
	e.writeStructHeader(3)
	e.writeResourceDescriptor(value.Projects)
	e.writeResourceDescriptor(value.ArchivedProjects)
	e.writeResourceDescriptor(value.TestRuns)
}

func (e *navigationFingerprintEncoder) writeManifest(ctx context.Context, value hubapi.NavigationManifest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.writeStructHeader(6)
	if err := e.writeString(ctx, value.GenerationID); err != nil {
		return err
	}
	e.writeUint64(value.Revision)
	e.writeSliceHeader(len(value.Sources))
	for _, source := range value.Sources {
		if err := e.writeSource(ctx, source); err != nil {
			return err
		}
	}
	if err := e.writeAttentionSummary(ctx, value.AttentionSummary); err != nil {
		return err
	}
	e.writeNavigationSections(value.Sections)
	e.writeNavigationCatalogs(value.Catalogs)
	return nil
}

func (e *navigationFingerprintEncoder) writePinSectionDescriptor(ctx context.Context, value hubapi.NavigationPinSectionDescriptor) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.writeStructHeader(3)
	if err := e.writeString(ctx, value.ID); err != nil {
		return err
	}
	if err := e.writeString(ctx, value.Name); err != nil {
		return err
	}
	e.writeInt(value.Count)
	return nil
}

func (e *navigationFingerprintEncoder) writePinSectionDescriptors(ctx context.Context, values []hubapi.NavigationPinSectionDescriptor) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.writeSliceHeader(len(values))
	for _, value := range values {
		if err := e.writePinSectionDescriptor(ctx, value); err != nil {
			return err
		}
	}
	return nil
}

func (e *navigationFingerprintEncoder) writeProjectMember(ctx context.Context, value hubapi.NavigationProjectMember) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.writeStructHeader(3)
	if err := e.writeString(ctx, value.Key); err != nil {
		return err
	}
	if err := e.writeString(ctx, value.Source); err != nil {
		return err
	}
	return e.writeString(ctx, value.WorkingDir)
}

func (e *navigationFingerprintEncoder) writeProjectSummary(ctx context.Context, value hubapi.NavigationProjectSummary) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.writeStructHeader(16)
	if err := e.writeString(ctx, value.Key); err != nil {
		return err
	}
	if err := e.writeString(ctx, value.Name); err != nil {
		return err
	}
	if err := e.writeString(ctx, value.WorkingDir); err != nil {
		return err
	}
	if err := e.writeString(ctx, value.RollupState); err != nil {
		return err
	}
	e.writeInt(value.RollupLive)
	e.writeInt(value.RollupAttn)
	e.writeBool(value.DefaultExpanded)
	e.writeInt(value.MoreCurrent)
	e.writeInt(value.MoreRecent)
	e.writeInt(value.MoreArchived)
	e.writeInt(value.Worktrees)
	e.writeBool(value.IsArchived)
	e.writeBool(value.Favorite)
	if err := e.writeStringSlice(ctx, value.Sources); err != nil {
		return err
	}
	e.writeSliceHeader(len(value.Members))
	for _, member := range value.Members {
		if err := e.writeProjectMember(ctx, member); err != nil {
			return err
		}
	}
	e.writeInt(value.SessionCount)
	return nil
}

func (e *navigationFingerprintEncoder) writeProjectSummaries(ctx context.Context, values []hubapi.NavigationProjectSummary) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.writeSliceHeader(len(values))
	for _, value := range values {
		if err := e.writeProjectSummary(ctx, value); err != nil {
			return err
		}
	}
	return nil
}

func (e *navigationFingerprintEncoder) writeQuestionPtr(ctx context.Context, value *hubapi.NavigationQuestion) error {
	e.writeByte('p')
	if value == nil {
		e.writeByte('0')
		return nil
	}
	e.writeByte('1')
	if err := ctx.Err(); err != nil {
		return err
	}
	e.writeStructHeader(3)
	if err := e.writeString(ctx, value.Text); err != nil {
		return err
	}
	if err := e.writeStringSlice(ctx, value.Options); err != nil {
		return err
	}
	e.writeInt(value.Count)
	return nil
}

func (e *navigationFingerprintEncoder) writeFailurePtr(ctx context.Context, value *hubapi.NavigationFailure) error {
	e.writeByte('p')
	if value == nil {
		e.writeByte('0')
		return nil
	}
	e.writeByte('1')
	if err := ctx.Err(); err != nil {
		return err
	}
	e.writeStructHeader(5)
	if err := e.writeString(ctx, value.Title); err != nil {
		return err
	}
	if err := e.writeString(ctx, value.CauseKind); err != nil {
		return err
	}
	if err := e.writeString(ctx, value.Provider); err != nil {
		return err
	}
	e.writeInt(value.Status)
	return e.writeTimePtr(ctx, value.ResumesAt)
}

func (e *navigationFingerprintEncoder) writeSubagentTallyPtr(ctx context.Context, value *hubapi.NavigationSubagentTally) error {
	e.writeByte('p')
	if value == nil {
		e.writeByte('0')
		return nil
	}
	e.writeByte('1')
	if err := ctx.Err(); err != nil {
		return err
	}
	e.writeStructHeader(3)
	e.writeInt(value.Running)
	e.writeInt(value.Failed)
	e.writeInt(value.Done)
	return nil
}

func (e *navigationFingerprintEncoder) writeTaskProgressPtr(ctx context.Context, value *hubapi.NavigationTaskProgress) error {
	e.writeByte('p')
	if value == nil {
		e.writeByte('0')
		return nil
	}
	e.writeByte('1')
	if err := ctx.Err(); err != nil {
		return err
	}
	e.writeStructHeader(5)
	e.writeInt(value.Total)
	e.writeInt(value.Done)
	e.writeInt(value.Cancelled)
	e.writeInt(value.CurrentID)
	return e.writeString(ctx, value.Current)
}

func (e *navigationFingerprintEncoder) writeSessionSummary(ctx context.Context, value hubapi.NavigationSessionSummary) error {
	if err := e.writeSessionSummaryWithoutChildren(ctx, value); err != nil {
		return err
	}
	return e.writeSessionSummaries(ctx, value.Children)
}

func (e *navigationFingerprintEncoder) writeSessionSummaryWithoutChildren(ctx context.Context, value hubapi.NavigationSessionSummary) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.writeStructHeader(41)
	if err := e.writeString(ctx, value.Ref); err != nil {
		return err
	}
	if err := e.writeString(ctx, value.HostID); err != nil {
		return err
	}
	if err := e.writeString(ctx, value.SessionID); err != nil {
		return err
	}
	if err := e.writeString(ctx, value.Title); err != nil {
		return err
	}
	if err := e.writeString(ctx, value.Project); err != nil {
		return err
	}
	if err := e.writeString(ctx, value.State); err != nil {
		return err
	}
	if err := e.writeString(ctx, value.Kind); err != nil {
		return err
	}
	e.writeBool(value.Manager)
	if err := e.writeString(ctx, value.Branch); err != nil {
		return err
	}
	e.writeBool(value.Favorite)
	e.writeBool(value.Rename)
	e.writeBool(value.Live)
	e.writeBool(value.AskPending)
	e.writeBool(value.AwaitingAnswer)
	e.writeBool(value.ApprovalPending)
	if err := e.writeString(ctx, value.ApprovalTool); err != nil {
		return err
	}
	if err := e.writeString(ctx, value.ApprovalTarget); err != nil {
		return err
	}
	e.writeBool(value.WakePending)
	if err := e.writeQuestionPtr(ctx, value.Question); err != nil {
		return err
	}
	if err := e.writeFailurePtr(ctx, value.Failure); err != nil {
		return err
	}
	if err := e.writeString(ctx, value.LastMessage); err != nil {
		return err
	}
	if err := e.writeString(ctx, value.ModelName); err != nil {
		return err
	}
	e.writeBool(value.Dormant)
	e.writeBool(value.Offline)
	e.writeBool(value.Archived)
	e.writeBool(value.DeletesChildren)
	if err := e.writeTimePtr(ctx, value.UpdatedAt); err != nil {
		return err
	}
	if err := e.writeTimePtr(ctx, value.CreatedAt); err != nil {
		return err
	}
	e.writeInt(value.MoreSubagents)
	if err := e.writeSubagentTallyPtr(ctx, value.Subagents); err != nil {
		return err
	}
	e.writeInt(value.OmittedDescendants)
	if err := e.writeTimePtr(ctx, value.TurnEndedAt); err != nil {
		return err
	}
	e.writeBool(value.Unseen)
	if err := e.writeTimePtr(ctx, value.SeenThrough); err != nil {
		return err
	}
	e.writeInt(value.RunningJobCount)
	if err := e.writeString(ctx, value.RunningJobCommand); err != nil {
		return err
	}
	if err := e.writeString(ctx, value.RunningJobIntent); err != nil {
		return err
	}
	e.writeInt(value.WatchCount)
	e.writeInt(value.ArmedWatchCount)
	return e.writeTaskProgressPtr(ctx, value.Tasks)
}

func (e *navigationFingerprintEncoder) writeTreeNodeSummaries(ctx context.Context, projection navigationProjection, rows []hubcore.TreeNode) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.writeSliceHeader(len(rows))
	projector := navigationProjector{projection: projection}
	for index := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		summary := projector.projectShallow(rows[index])
		if err := e.writeSessionSummaryWithoutChildren(ctx, summary); err != nil {
			return err
		}
		if err := e.writeTreeNodeSummaries(ctx, projection, rows[index].Children); err != nil {
			return err
		}
	}
	return nil
}

func (e *navigationFingerprintEncoder) writeProjectLogicalNodes(ctx context.Context, projection navigationProjection, catalog navigationResourceKind, summary hubapi.NavigationProjectSummary, current, recent []hubcore.TreeNode) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.writeStructHeader(4)
	if err := e.writeString(ctx, string(catalog)); err != nil {
		return err
	}
	if err := e.writeProjectSummary(ctx, summary); err != nil {
		return err
	}
	if err := e.writeTreeNodeSummaries(ctx, projection, current); err != nil {
		return err
	}
	return e.writeTreeNodeSummaries(ctx, projection, recent)
}

func (e *navigationFingerprintEncoder) writeSessionSummaries(ctx context.Context, values hubapi.NavigationArray[hubapi.NavigationSessionSummary]) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.writeSliceHeader(len(values))
	for index := range values {
		if err := e.writeSessionSummary(ctx, values[index]); err != nil {
			return err
		}
	}
	return nil
}

func (e *navigationFingerprintEncoder) writeSessionLocation(ctx context.Context, value hubapi.NavigationSessionLocation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.writeStructHeader(10)
	if err := e.writeString(ctx, value.GenerationID); err != nil {
		return err
	}
	e.writeUint64(value.Revision)
	if err := e.writeString(ctx, value.Ref); err != nil {
		return err
	}
	if err := e.writeString(ctx, value.TopLevelRef); err != nil {
		return err
	}
	if err := e.writeString(ctx, value.Catalog); err != nil {
		return err
	}
	if err := e.writeString(ctx, value.ProjectKey); err != nil {
		return err
	}
	e.writeBool(value.TopLevel)
	if err := e.writeString(ctx, value.Tier); err != nil {
		return err
	}
	if err := e.writeString(ctx, value.PinSectionID); err != nil {
		return err
	}
	e.writeByte('p')
	if value.Session == nil {
		e.writeByte('0')
		return nil
	}
	e.writeByte('1')
	return e.writeSessionSummary(ctx, *value.Session)
}

func (e *navigationFingerprintEncoder) writeAny(ctx context.Context, value any) error {
	switch typed := value.(type) {
	case nil:
		if err := ctx.Err(); err != nil {
			return err
		}
		e.writeByte('0')
		return nil
	case string:
		if err := ctx.Err(); err != nil {
			return err
		}
		return e.writeString(ctx, typed)
	case hubapi.NavigationManifest:
		return e.writeManifest(ctx, typed)
	case hubapi.NavigationSessionSummary:
		return e.writeSessionSummary(ctx, typed)
	case hubapi.NavigationArray[hubapi.NavigationSessionSummary]:
		return e.writeSessionSummaries(ctx, typed)
	case []hubapi.NavigationSessionSummary:
		return e.writeSessionSummaries(ctx, typed)
	case hubapi.NavigationSessionLocation:
		return e.writeSessionLocation(ctx, typed)
	case hubapi.NavigationPinSectionDescriptor:
		return e.writePinSectionDescriptor(ctx, typed)
	case []hubapi.NavigationPinSectionDescriptor:
		return e.writePinSectionDescriptors(ctx, typed)
	case hubapi.NavigationProjectSummary:
		return e.writeProjectSummary(ctx, typed)
	case []hubapi.NavigationProjectSummary:
		return e.writeProjectSummaries(ctx, typed)
	case hubapi.NavigationProjectMember:
		return e.writeProjectMember(ctx, typed)
	case time.Time:
		if err := ctx.Err(); err != nil {
			return err
		}
		return e.writeTime(ctx, typed)
	default:
		return e.writeReflectValue(ctx, reflect.ValueOf(value))
	}
}

func navigationLogicalFingerprintContext(ctx context.Context, value any) (navigationFingerprint, error) {
	encoder := acquireNavigationFingerprintEncoder()
	defer releaseNavigationFingerprintEncoder(encoder)
	if err := encoder.writeAny(ctx, value); err != nil {
		return navigationFingerprint{}, err
	}
	return encoder.finish(), nil
}

// writeReflectValue is a deterministic structural encoding used only for
// logical equality of values outside the typed navigation fast paths. It checks
// cancellation at every scalar, collection element, struct field, pointer
// recursion, and bounded string chunk; no whole resource is ever marshaled into
// an intermediate byte slice.
func (e *navigationFingerprintEncoder) writeReflectValue(ctx context.Context, value reflect.Value) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !value.IsValid() {
		e.writeByte('0')
		return nil
	}
	if value.Type() == navigationTimeType {
		return e.writeTime(ctx, value.Interface().(time.Time))
	}

	switch value.Kind() {
	case reflect.Interface:
		e.writeByte('i')
		if value.IsNil() {
			e.writeByte('0')
			return nil
		}
		return e.writeReflectValue(ctx, value.Elem())
	case reflect.Pointer:
		e.writeByte('p')
		if value.IsNil() {
			e.writeByte('0')
			return nil
		}
		e.writeByte('1')
		return e.writeReflectValue(ctx, value.Elem())
	case reflect.Struct:
		e.writeStructHeader(uint64(value.NumField()))
		for _, field := range value.Fields() {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := e.writeReflectValue(ctx, field); err != nil {
				return err
			}
		}
		return nil
	case reflect.Slice, reflect.Array:
		e.writeSliceHeader(value.Len())
		for index := range value.Len() {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := e.writeReflectValue(ctx, value.Index(index)); err != nil {
				return err
			}
		}
		return nil
	case reflect.Map:
		if value.Type().Key().Kind() != reflect.String {
			return fmt.Errorf("fingerprint navigation value: unsupported map key %s", value.Type().Key())
		}
		e.writeByte('m')
		keys := value.MapKeys()
		slices.SortFunc(keys, func(a, b reflect.Value) int { return cmp.Compare(a.String(), b.String()) })
		e.writeUintRaw(uint64(len(keys)))
		for _, key := range keys {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := e.writeStringContents(ctx, key.String()); err != nil {
				return err
			}
			if err := e.writeReflectValue(ctx, value.MapIndex(key)); err != nil {
				return err
			}
		}
		return nil
	case reflect.String:
		return e.writeString(ctx, value.String())
	case reflect.Bool:
		e.writeBool(value.Bool())
		return nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		e.writeByte('n')
		e.writeUintRaw(uint64(value.Int()))
		return nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		e.writeUint64(value.Uint())
		return nil
	case reflect.Float32:
		e.writeByte('f')
		e.writeUintRaw(uint64(math.Float32bits(float32(value.Float()))))
		return nil
	case reflect.Float64:
		e.writeByte('d')
		e.writeUintRaw(math.Float64bits(value.Float()))
		return nil
	default:
		return fmt.Errorf("fingerprint navigation value: unsupported %s", value.Kind())
	}
}

// commitFlightTargets makes a shared capture one logical mutation. Joined
// refresh calls must not replay its exact invalidations or advance sequence a
// second time after the first caller has committed them.
func (s *NavigationService) commitTargetsLocked(changes map[navigationResourceKey]bool, hint navigationChangeHint) (hubapi.NavigationMutation, error) {
	targetSet := make(map[string]appwire.NavigationInvalidationTarget)
	add := func(key navigationResourceKey, revision uint64) {
		if target, ok := navigationTargetForResource(key, revision); ok {
			targetSet[navigationTargetIdentity(target)] = target
		}
	}
	for key, changed := range changes {
		if !changed {
			continue
		}
		state := s.resources[key]
		for _, dependency := range state.Dependencies {
			dependencyState, exists := s.resources[dependency]
			if !exists {
				dependencyState = state
			}
			add(dependency, dependencyState.Revision)
		}
	}
	// A source change may need a manifest re-read even when this rebuild
	// produced no delta: see navigationChangeHint.Sources.
	if hint.Sources {
		manifestKey := navigationResourceKey{Kind: navigationResourceManifest}
		add(manifestKey, s.resources[manifestKey].Revision)
	}
	if len(targetSet) == 0 {
		return hubapi.NavigationMutation{GenerationID: s.generation, Targets: hubapi.NavigationArray[appwire.NavigationInvalidationTarget]{}}, nil
	}
	targets := make(hubapi.NavigationArray[appwire.NavigationInvalidationTarget], 0, len(targetSet)+1)
	for _, target := range targetSet {
		targets = append(targets, target)
	}
	slices.SortFunc(targets, func(a, b appwire.NavigationInvalidationTarget) int {
		return cmp.Compare(navigationTargetIdentity(a), navigationTargetIdentity(b))
	})
	// A session archive can publish an independent broad change before the
	// scheduler runs. Its later no-op capture cannot publish the fallback.
	if hint.AllLoadedProjects || (hint.SessionArchive && s.pendingHint.AllLoadedProjects) {
		targets = append(targets, appwire.NavigationInvalidationTarget{Kind: appwire.NavigationTargetAllLoadedProjects})
	}
	if s.sequence >= maxNavigationSafeInteger {
		return hubapi.NavigationMutation{}, errors.New("navigation sequence exceeds JavaScript safe integer")
	}
	s.sequence++
	return hubapi.NavigationMutation{GenerationID: s.generation, Targets: targets}, nil
}

func navigationTargetIdentity(target appwire.NavigationInvalidationTarget) string {
	return string(target.Kind) + "\x00" + target.Section + "\x00" + target.SectionID + "\x00" + target.Catalog + "\x00" + target.ProjectKey
}

func navigationTargetForResource(key navigationResourceKey, revision uint64) (appwire.NavigationInvalidationTarget, bool) {
	switch key.Kind {
	case navigationResourceManifest:
		return appwire.NavigationInvalidationTarget{Kind: appwire.NavigationTargetManifest, Revision: revision}, true
	case navigationResourceLive, navigationResourceNeedsYou:
		return appwire.NavigationInvalidationTarget{Kind: appwire.NavigationTargetSection, Section: string(key.Kind), Revision: revision}, true
	case navigationResourcePinCatalog:
		return appwire.NavigationInvalidationTarget{Kind: appwire.NavigationTargetPinCatalog, Revision: revision}, true
	case navigationResourcePinSection:
		return appwire.NavigationInvalidationTarget{Kind: appwire.NavigationTargetPinSection, SectionID: key.SectionID, Revision: revision}, true
	case navigationResourceProjects, navigationResourceArchivedProjects, navigationResourceTestRuns:
		return appwire.NavigationInvalidationTarget{Kind: appwire.NavigationTargetCatalog, Catalog: string(key.Kind), Revision: revision}, true
	case navigationResourceProject:
		return appwire.NavigationInvalidationTarget{Kind: appwire.NavigationTargetProject, ProjectKey: key.ProjectKey, Revision: revision}, true
	default:
		return appwire.NavigationInvalidationTarget{}, false
	}
}

// Start owns a resettable lifecycle scheduler. Empty snapshots and failures are
// retried; invalidation wakes an earlier-boundary wait immediately.
func (s *NavigationService) Start(ctx context.Context) {
	defer s.stopLifecycle()
	for {
		_, err := s.ensureSnapshot(ctx, false, nil)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if _, keepGoing := s.waitUntil(ctx, s.now().Add(s.retryAfter)); !keepGoing {
				return
			}
			s.refreshPending(ctx)
			continue
		}
		s.mu.Lock()
		boundary := time.Time{}
		if s.core != nil {
			boundary = s.core.nextBoundary
		}
		s.mu.Unlock()
		if boundary.IsZero() {
			if _, keepGoing := s.waitUntil(ctx, s.now().Add(s.retryAfter)); !keepGoing {
				return
			}
			// A pending invalidation still needs its forced refresh here: with
			// no boundary this branch parked and continued without consuming it,
			// so a source hint whose rebuild had no fingerprint delta never
			// published. refreshPending keeps the existing failure pacing.
			s.refreshPending(ctx)
			continue
		}
		// A failed forced refresh paces its retry: park no longer than the
		// next-attempt time rather than the full snapshot boundary, so the
		// pending invalidation is attempted again promptly instead of
		// spinning (immediate wake) or parking for up to 24h (boundary).
		wait, retryPark := boundary, false
		if at, pending := s.pendingAttemptAt(); pending && !at.IsZero() && at.Before(wait) {
			wait, retryPark = at, true
		}
		elapsed, keepGoing := s.waitUntil(ctx, wait)
		if !keepGoing {
			return
		}
		// Only a park on the snapshot boundary that ran its deadline out is a
		// time invalidation. A retry-deadline park elapsing retries the
		// already-pending invalidation as-is, stamping no hint and consuming
		// no epoch; refreshPending itself declines when nothing is pending or
		// the next attempt is still paced into the future.
		if elapsed && !retryPark {
			s.Invalidate(navigationChangeHint{Time: true})
		}
		s.refreshPending(ctx)
	}
}

func (s *NavigationService) refreshPending(ctx context.Context) {
	hint, epoch, ok := s.snapshotPendingHint()
	if !ok {
		return
	}
	// A failed forced refresh must not retry at spin speed: a re-armed wake
	// token is consumed immediately by the Start loop's wait helpers (their
	// wake arm beats every timer), so the loop would cycle at channel-consume
	// speed under a persistently failing source. Instead record the earliest
	// retry time; the Start loop waits until it (bounded by retryAfter)
	// before attempting the pending invalidation again.
	if at, pending := s.pendingAttemptAt(); pending && s.now().Before(at) {
		return
	}
	mutation, err := s.Refresh(ctx, hint)
	if err != nil || mutation.Deferred {
		s.mu.Lock()
		if s.pendingEpoch == epoch {
			// The pending hint was NOT consumed by a successful build, so it
			// stays armed as-is. Merging the snapshot into s.pendingHint would
			// append the Projects slice onto itself (snapshotPendingHint's value
			// copy shares the backing array), doubling it per failed retry.
			s.pendingInvalidation = true
			s.nextAttemptAt = s.now().Add(s.retryAfter)
		}
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	// Clear only the exact pending epoch consumed by this flight. A same-value
	// invalidation racing after commit still advances the epoch and remains
	// pending for a subsequent forced capture — and, like any fresh
	// invalidation, must not inherit this flight's failure pacing.
	if s.pendingEpoch == epoch {
		s.pendingHint = navigationChangeHint{}
		s.pendingInvalidation = false
		s.nextAttemptAt = time.Time{}
		navigationPendingCleared()
	}
	s.mu.Unlock()
}

func (s *NavigationService) snapshotPendingHint() (navigationChangeHint, uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pendingHint, s.pendingEpoch, s.pendingInvalidation
}

// pendingAttemptAt reports the earliest time the pending invalidation may be
// attempted again (zero when the next attempt is not paced) and whether an
// invalidation is pending at all.
func (s *NavigationService) pendingAttemptAt() (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nextAttemptAt, s.pendingInvalidation
}

func (s *NavigationService) invalidationPending() bool {
	_, pending := s.pendingAttemptAt()
	return pending
}

// waitUntil parks until deadline, an invalidation wake, or cancellation.
// elapsed reports that the deadline itself passed (a wake reports false);
// keepGoing is false only on cancellation.
func (s *NavigationService) waitUntil(ctx context.Context, deadline time.Time) (elapsed, keepGoing bool) {
	timer := s.newTimer(max(deadline.Sub(s.now()), 0))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false, false
	case <-s.wake:
		return false, true
	case <-timer.C():
		return true, true
	}
}

type navigationAvailabilityError struct{ err error }

func (e navigationAvailabilityError) Error() string   { return e.err.Error() }
func (e navigationAvailabilityError) Unwrap() error   { return e.err }
func (e navigationAvailabilityError) StatusCode() int { return 503 }
func navigationUnavailable(err error) error           { return navigationAvailabilityError{err: err} }

type navigationNotFoundError struct {
	kind       navigationResourceKind
	known      bool
	generation string
	revision   uint64
}

func (e navigationNotFoundError) Error() string   { return "navigation resource not found" }
func (e navigationNotFoundError) StatusCode() int { return 404 }

// Semantic removes representation-only pagination and version fields. One
// section/catalog/project revision governs every page of that logical resource.
func (key navigationResourceKey) Semantic() navigationResourceKey {
	key = key.canonical()
	key.Generation = ""
	key.Revision = 0
	switch key.Kind {
	case navigationResourceLive, navigationResourceNeedsYou, navigationResourcePinCatalog, navigationResourcePinSection,
		navigationResourceProjects, navigationResourceArchivedProjects, navigationResourceTestRuns:
		key.Offset, key.Limit = 0, 0
	case navigationResourceProject:
		key.Catalog = ""
		key.SortKey = ""
	case navigationResourceProjectPage:
		key.Kind, key.Catalog, key.Tier, key.Offset, key.Limit = navigationResourceProject, "", "", 0, 0
		key.SortKey = ""
	}
	return key
}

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
	tree := hubBuildNavigationTree(snapshot.metas, snapshot.live, decisions, snapshot.projects)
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
