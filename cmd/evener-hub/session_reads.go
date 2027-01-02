package hub

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/internal/appitempaging"
)

// A Manager read is deliberately below the runtime tool-result cap. This
// leaves space for the envelope and follow-up arguments. Tasks shrink by
// complete rows, never by clipping task text.
const managerReadMaxJSONBytes = 256 << 10

const managerTaskPageMaxJSONBytes = managerReadMaxJSONBytes - 4096

// discoveryRosterLimit collects a whole roster before discovery pages it.
// A zero limit is not whole-roster: app_threadlist reads past entries with a
// 100-row default when the limit is unset, so saved sessions beyond the first
// hundred would never reach the merge, the sort, or a page. The caller's own
// limit is applied after the cursor.
const discoveryRosterLimit = 1 << 20

// discoveryDefaultPageSize bounds a discovery read that names no page size,
// so one big roster still answers a page and a cursor.
const discoveryDefaultPageSize = 100

func (o *sessionOperations) discover(ctx context.Context, caller appwire.ManagerView, params appwire.ThreadListParams) (appwire.SessionDiscovery, error) {
	builtAtTime := time.Now()
	builtAt := builtAtTime.UnixMilli()
	ctx = appsource.WithThreadListBuiltAt(ctx, builtAtTime)
	// Discovery owns the roster order and its page boundary, so it asks every
	// source, and the disk index, for the whole roster: a source-side limit
	// would cut a different page than the documented order, and a cursor would
	// then resume in the wrong place.
	listParams := params
	listParams.Limit = discoveryRosterLimit
	threads, sourceStates, pastPending, facts, err := hubThreadListForDiscovery(ctx, o.cfg, o.sources, listParams)
	if err != nil {
		return appwire.SessionDiscovery{}, err
	}
	for _, sourceID := range params.SourceIDs {
		if sourceStates[sourceID] == "" {
			return appwire.SessionDiscovery{}, appwire.SessionUnavailable("source unavailable: " + sourceID)
		}
	}
	if caller.ProjectManager {
		allowed := o.managerTargets(ctx, caller)
		threads.Data = slices.DeleteFunc(threads.Data, func(row appwire.Thread) bool {
			return row.Evener.Manager || !allowed(discoveryThreadRef(row))
		})
	}
	o.rosterBroker().enrichDiscovery(threads.Data)
	threads.Data = sortDiscoveryThreads(threads.Data)
	if params.Cursor != "" {
		key, err := decodeDiscoveryCursor(params.Cursor)
		if err != nil {
			return appwire.SessionDiscovery{}, appwire.InvalidParams("invalid discovery cursor")
		}
		threads.Data = discoveryRowsAfter(threads.Data, key)
	}
	pageLimit := params.Limit
	if pageLimit <= 0 {
		pageLimit = discoveryDefaultPageSize
	}
	more := len(threads.Data) > pageLimit
	if more {
		threads.Data = threads.Data[:pageLimit]
		threads.NextCursor = encodeDiscoveryCursor(threads.Data[len(threads.Data)-1])
	}
	// The list pipeline deliberately leaves local roots unresolved: discovery
	// owns its page boundary, so only the rows this read returns read their
	// saved metadata for the artifact and scratch directories.
	// The page answers from the publication the list core captured after
	// collecting the sources, so a delegate the local source saw listing this
	// request is stamped from the same roster the core saw it in.
	pageCtx := withHubThreadFacts(ctx, facts)
	stampLocalThreadRoots(pageCtx, o.cfg, threads.Data, pastPending)
	// Detail is owed only to the page that survives paging: the roster was
	// ordered on resident rows, so one meta.json per returned row is the whole
	// disk cost of a discovery read.
	if err := fillPastThreadDetails(pageCtx, o.cfg, threads.Data, pastPending); err != nil {
		return appwire.SessionDiscovery{}, err
	}
	// The page fill replaces a skeleton with the summary read from meta.json,
	// which does not carry the canonical project identity the roster annotates
	// before paging. Re-annotate the returned page so discovery answers the same
	// project fields as thread/list for the same saved session.
	annotateThreadProjects(threads.Data, threadProjectResolver(o.cfg))
	if params.StatusOnly {
		trimDiscoveryRows(threads.Data)
	}
	discovery := appwire.SessionDiscovery{Threads: threads, Sources: []appwire.SessionSource{{ID: "local", State: sourceStates["local"]}}, BuiltAt: builtAt}
	seen := map[string]bool{"local": true}
	hosts := o.cfg.RemoteHostRegistry
	if hosts == nil {
		hosts = hostRegistryFromConfig(o.cfg)
	}
	catalog := newHubHostManager(o.sources, nil, o.cfg, "", hosts, nil)
	listed, err := catalog.List(ctx, appwire.EmptyParams{})
	if err != nil {
		return discovery, err
	}
	// Only public source identity leaves this call. HostRow includes private SSH
	// paths and administration state, which are not Manager discovery data.
	for _, host := range listed.Hosts {
		if host.Removed || seen[host.Name] {
			continue
		}
		state := sourceStates[host.Name]
		if state == "" {
			if sourceAllowedForList(host.Name, params) {
				state = appwire.SessionSourceSkippedUnattached
			} else {
				state = appwire.SessionSourceNotSelected
			}
		}
		discovery.Sources = append(discovery.Sources, appwire.SessionSource{ID: host.Name, State: state})
		seen[host.Name] = true
	}
	for _, source := range o.sources.All() {
		if !seen[source.ID()] {
			discovery.Sources = append(discovery.Sources, appwire.SessionSource{ID: source.ID(), State: sourceStates[source.ID()]})
			seen[source.ID()] = true
		}
	}
	return discovery, nil
}

// discoveryCursor names a position in the discovery order: the creation time
// and source-qualified ref of the last row a page returned. Both are stable
// for the life of a session, so a cursor never skips or repeats a row that
// merely moved in a between-reads update.
type discoveryCursor struct {
	Created int64  `json:"c"`
	Ref     string `json:"r"`
}

func encodeDiscoveryCursor(row appwire.Thread) string {
	raw, _ := json.Marshal(discoveryCursor{Created: row.CreatedAt, Ref: discoveryThreadRef(row)})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeDiscoveryCursor(cursor string) (discoveryCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return discoveryCursor{}, errors.New("invalid cursor")
	}
	var key discoveryCursor
	if err := json.Unmarshal(raw, &key); err != nil || key.Ref == "" {
		return discoveryCursor{}, errors.New("invalid cursor")
	}
	return key, nil
}

// sortDiscoveryThreads puts the merged roster in the documented discovery
// order: newest creation first, then source-qualified ref ascending. Creation
// time and ref never change, so successive reads are diffable and a cursor
// names a fixed position; update time does change and would reshuffle rows
// under a paging reader.
func sortDiscoveryThreads(rows []appwire.Thread) []appwire.Thread {
	slices.SortStableFunc(rows, func(a, b appwire.Thread) int {
		if c := cmp.Compare(b.CreatedAt, a.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(discoveryThreadRef(a), discoveryThreadRef(b))
	})
	return rows
}

// discoveryRowsAfter drops the rows up to and including the cursor's own
// position, in sortDiscoveryThreads' order. A cursor whose row has left the
// roster still resumes after that row's place.
func discoveryRowsAfter(rows []appwire.Thread, key discoveryCursor) []appwire.Thread {
	for len(rows) > 0 && !discoveryRowAfter(rows[0], key) {
		rows = rows[1:]
	}
	return rows
}

func discoveryRowAfter(row appwire.Thread, key discoveryCursor) bool {
	if row.CreatedAt != key.Created {
		return row.CreatedAt < key.Created
	}
	return discoveryThreadRef(row) > key.Ref
}

func discoveryThreadRef(row appwire.Thread) string {
	if row.Evener.Ref != "" {
		return row.Evener.Ref
	}
	ref := appwire.Ref{SourceID: row.Source, ThreadID: envvars.FirstNonEmpty(row.ID, row.SessionID)}
	if ref.SourceID != "" && ref.ThreadID != "" {
		return ref.String()
	}
	return envvars.FirstNonEmpty(row.ID, row.SessionID)
}

// trimDiscoveryRows keeps only the row detail a fleet status read needs: the
// row identity and status stay, the preview and title go, and the diagnostics
// collapse to the jobs and watches a liveness probe reads plus each delegate's
// identity and lifecycle. Tool, skill, plugin, MCP, hook and command catalogs
// and every delegate's task or report are dropped.
func trimDiscoveryRows(rows []appwire.Thread) {
	for i := range rows {
		rows[i].Preview = ""
		rows[i].Name = ""
		diagnostics := rows[i].Evener.Diagnostics
		if diagnostics == nil {
			continue
		}
		delegates := make([]appwire.EvenerDelegateInfo, len(diagnostics.Delegates))
		for j, delegate := range diagnostics.Delegates {
			delegates[j] = appwire.EvenerDelegateInfo{
				RunGeneration: delegate.RunGeneration, DelegateID: delegate.DelegateID,
				ChildSessionID: delegate.ChildSessionID, Lifecycle: delegate.Lifecycle,
			}
		}
		rows[i].Evener.Diagnostics = &appwire.EvenerDiagnostics{
			Jobs: diagnostics.Jobs, Watches: diagnostics.Watches, Delegates: delegates,
		}
	}
}

func (o *sessionOperations) turnsFromRead(ctx context.Context, p appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
	mode := readThread
	if p.MessagesOnly() {
		mode = readMessageWindow
	}
	read, err := o.readCore(ctx, appwire.ThreadReadParams{
		Ref: p.Ref, ThreadID: p.ThreadID, IncludeTurns: true, ItemLimit: p.ItemLimit,
		ThreadWindowParams: p.ThreadWindowParams,
	}, false, mode)
	if err != nil {
		return appwire.ThreadTurnsListResponse{}, err
	}
	return appsource.ReadHistoryIdentity(read).StampPage(appwire.ThreadTurnsListResponse{
		Data: read.Thread.Turns, NextCursor: read.OlderCursor, Window: read.Window,
	}), nil
}

func (o *sessionOperations) turns(ctx context.Context, p appwire.ThreadTurnsListParams) (result appwire.ThreadTurnsListResponse, resultErr error) {
	p.Ref = canonicalTurnsListRef(p.Ref, p.ThreadID)
	if p.Cursor == "" {
		messagesOnly := p.MessagesOnly()
		if messagesOnly {
			var timing *messageWindowTiming
			ctx, timing = startMessageWindowTiming(ctx)
			defer func() { timing.log(o.relays, result.Data, resultErr != nil) }()
		}
		// A messages-only client needs no thread metadata. A caller asking
		// for serving facts also needs the execution frontier, which only
		// thread/read can supply when the peer lacks versioned history.
		if !messagesOnly || appwire.HistoryServingFactsRequested(ctx) {
			return o.turnsFromRead(ctx, p)
		}
		ref, err := appwire.ParseRef(p.Ref)
		if err != nil || ref.SourceID == appwire.LocalSourceID {
			return o.turnsFromRead(ctx, p)
		}
	}
	if err := appwire.ValidateThreadTurnsListParams(p); err != nil {
		return appwire.ThreadTurnsListResponse{}, err
	}
	source, err := sourceForThreadWithDeletionFence(ctx, o.cfg, o.sources, p.Ref, p.ThreadID)
	if p.Cursor == "" {
		if isTargetDeletedError(err) {
			return appwire.ThreadTurnsListResponse{}, err
		}
		remote, ok := source.(*appsource.RemoteHubSource)
		if err != nil || !ok {
			// The read path resolves local history and missing sources.
			return o.turnsFromRead(ctx, p)
		}
		return liveTranscriptWindowOwned(ctx, remote, p, o)
	}
	liveAttempted := err == nil
	if err == nil {
		if p.TurnWindow != nil {
			page, continuationErr := liveTranscriptWindowOwned(ctx, source, p, o)
			if continuationErr == nil {
				return page, nil
			}
			err = continuationErr
		} else {
			// The initial Manager read mints a hub-owned cursor through the
			// candidate machinery; the continuation must resolve it the same
			// way. A raw ListTurns forwards that cursor to the daemon, which
			// rejects the foreign identity as stale. The handled flag needs no
			// inspection here: without an error it only distinguishes a packed
			// page from a legacy source's page, and both are success.
			page, _, listErr := listItemTurns(ctx, source, p, nil)
			if listErr == nil {
				return page, nil
			}
			err = listErr
		}
	}
	if !isDeadSessionError(err) {
		return appwire.ThreadTurnsListResponse{}, err
	}
	page, ok, pastErr := pastThreadTurnsListOwned(ctx, o.cfg, p, func(options *transcriptWindowPackOptions) {
		o.retainCanonicalWindowOptions(options)
	})
	if pastErr != nil {
		// A failed saved continuation inherits this read's own evidence about
		// ownership, exactly as the plain listing above does. Without the stamp
		// it carries the typed diagnostic and no boot generation at all, so a
		// caller cannot tell established absence from unknown ownership — and a
		// window-bearing cursor request is the one form that lands here.
		return appwire.ThreadTurnsListResponse{}, savedHistoryStampFor(ctx, o.cfg, appwire.ThreadReadParams{Ref: p.Ref, ThreadID: p.ThreadID}, err)(pastErr)
	}
	if ok {
		if liveAttempted && page.ServingFacts != nil {
			facts := *page.ServingFacts
			facts.FallbackReason = "live-read-failed"
			page.ServingFacts = &facts
		}
		return page, nil
	}
	return appwire.ThreadTurnsListResponse{}, err
}

// canonicalTurnsListRef names the thread a turns-list request addresses when it
// carries a thread id but no ref. Cursors and the saved index key on the
// canonical ref, and a thread id addresses the local source (sourceForThread
// treats that pair the same either way).
func canonicalTurnsListRef(ref, threadID string) string {
	if strings.TrimSpace(ref) != "" || strings.TrimSpace(threadID) == "" {
		return ref
	}
	return appwire.Ref{SourceID: appwire.LocalSourceID, ThreadID: strings.TrimSpace(threadID)}.String()
}

func continueLiveTranscriptWindow(ctx context.Context, source appsource.Source, params appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
	return liveTranscriptWindowOwned(ctx, source, params, nil)
}

func liveTranscriptWindowOwned(
	ctx context.Context,
	source appsource.Source,
	params appwire.ThreadTurnsListParams,
	owner *sessionOperations,
) (appwire.ThreadTurnsListResponse, error) {
	// A remote hub can serve saved windows without a live daemon. Consult
	// the roster only if the peer cannot serve the requested window.
	var refusal error
	if remote, ok := source.(*appsource.RemoteHubSource); ok {
		continuation := params.Cursor != ""
		var page appwire.ThreadTurnsListResponse
		var listErr error
		if !continuation && owner != nil {
			// Initial message windows are non-subscribing reads. A cursor
			// instead names one specific page and cannot recover by retrying.
			timing, _ := ctx.Value(messageWindowTimingKey{}).(*messageWindowTiming)
			page, listErr = liveThreadRead(ctx, owner.relays, remote, appwire.ThreadReadParams{}, func(readCtx context.Context) (appwire.ThreadTurnsListResponse, error) {
				started := time.Now()
				response, err := remote.ListTurns(readCtx, params)
				if timing != nil {
					timing.record(remote, started, response.Data, nil)
				}
				return response, err
			})
		} else {
			page, listErr = remote.ListTurns(ctx, params)
		}
		latestWindow := params.TurnWindow != nil && params.TurnWindow.Latest > 0
		if listErr == nil && page.Window != nil {
			if err := appwire.ValidateThreadTurnsListItemResponse(page); err != nil {
				return appwire.ThreadTurnsListResponse{}, err
			}
			thread := enrichSourcedThreadImages(source, appwire.Thread{Turns: page.Data})
			page.Data = thread.Turns
			if owner != nil {
				// The page carries no thread identity. Only an explicit threadId
				// survives into the fetch: the peer resolves a ref with no threadId
				// itself, and a cleared workspace ref resolves to its live
				// replacement, so naming the ref's own (pre-Clear) session would
				// miss it. A continuation that named its journal keeps that one.
				if err := owner.retainRemoteWindowItems(ctx, remote, params.Ref, strings.TrimSpace(params.ThreadID), thread); err != nil {
					return appwire.ThreadTurnsListResponse{}, err
				}
			}
			return page, nil
		}
		if listErr != nil && !isOlderPeerWindowRefusal(listErr) {
			return appwire.ThreadTurnsListResponse{}, listErr
		}
		if !continuation {
			if params.TurnWindow == nil {
				return page, listErr
			}
			// Only a latest window can be rebuilt from a legacy read.
			if latestWindow && owner != nil {
				return owner.turnsFromRead(ctx, params)
			}
			if listErr != nil {
				return appwire.ThreadTurnsListResponse{}, listErr
			}
			return appwire.ThreadTurnsListResponse{}, appwire.WindowUnsupportedOnDaemon()
		}
		// A controller-owned cursor can resume a locally rebuilt window.
		refusal = listErr
	}
	advertised := sourceAdvertisesWindowRead(ctx, source, params.Ref, params.ThreadID)
	if refusal != nil && advertised {
		return appwire.ThreadTurnsListResponse{}, refusal
	}
	itemLimit, err := normalizeTranscriptWindowItemLimit(params.TurnWindow, params.ItemLimit, params.ItemsView)
	if err != nil {
		return appwire.ThreadTurnsListResponse{}, err
	}
	hubCompatibility := !advertised
	var candidates transcriptItemCandidateResult
	var read appwire.ThreadReadResponse
	if hubCompatibility {
		readParams := appwire.ThreadReadParams{
			Ref: params.Ref, ThreadID: params.ThreadID, IncludeTurns: true, ItemLimit: itemLimit,
			ThreadWindowParams: params.ThreadWindowParams,
		}
		sourceParams := readParams
		sourceParams.ThreadWindowParams = appwire.ThreadWindowParams{}
		sourceParams.ItemLimit = appwire.TranscriptItemPageLimit
		read, err = source.ReadThread(ctx, sourceParams)
		if err != nil {
			return appwire.ThreadTurnsListResponse{}, err
		}
		loader, loadErr := newCompatibilityTranscriptWindowLoader(ctx, source, readParams, read)
		if loadErr != nil {
			return appwire.ThreadTurnsListResponse{}, loadErr
		}
		loaded, _, resolveErr := resolveTranscriptWindowContinuation(ctx, params, itemLimit, loader.load)
		if resolveErr != nil {
			return appwire.ThreadTurnsListResponse{}, resolveErr
		}
		candidates = loaded.Result
		read.Thread = loaded.Thread
	} else {
		loaded, _, resolveErr := resolveTranscriptWindowContinuation(ctx, params, itemLimit, func(ctx context.Context, selector *appwire.ThreadTurnWindow) (transcriptWindowLoadedRange, error) {
			windowParams := params.ThreadWindowParams
			windowParams.TurnWindow = selector
			readParams := appwire.ThreadReadParams{
				Ref: params.Ref, ThreadID: params.ThreadID, IncludeTurns: true, ItemLimit: itemLimit,
				ThreadWindowParams: windowParams,
			}
			if _, local := source.(*appsource.LocalDaemonSource); local && readParams.MessagesOnly() {
				readParams.ThreadContentParams = appwire.MessageContent()
			}
			loadedRead, loadErr := source.ReadThread(ctx, readParams)
			if loadErr != nil {
				return transcriptWindowLoadedRange{}, loadErr
			}
			result, loadErr := sourceItemCandidateResultForRead(ctx, source, readParams, loadedRead)
			if loadErr != nil {
				return transcriptWindowLoadedRange{}, loadErr
			}
			return transcriptWindowLoadedRange{Result: result, Thread: loadedRead.Thread}, nil
		})
		if resolveErr != nil {
			return appwire.ThreadTurnsListResponse{}, resolveErr
		}
		candidates = loaded.Result
		read.Thread = loaded.Thread
	}
	appliedBy, fetchOrigin := transcriptWindowOrigin(source, hubCompatibility)
	var options transcriptWindowPackOptions
	if owner != nil {
		options = owner.canonicalWindowOptions(
			source, read.Thread, candidates, params.ThreadWindowParams, itemLimit, appliedBy, fetchOrigin,
			strings.TrimSpace(params.ThreadID),
		)
	} else {
		options = transcriptWindowOptionsFor(candidates, params.ThreadWindowParams, itemLimit, appliedBy, fetchOrigin)
		options.CanonicalizeCandidates = func(candidates []appitempaging.TranscriptItemCandidate) ([]appitempaging.TranscriptItemCandidate, error) {
			return canonicalizeTranscriptItemCandidates(source, read.Thread, candidates)
		}
	}
	configureTranscriptWindowResponseFit(&options, params)
	packed, err := packThreadTurnsWindowItemCandidates(candidates, func(response appwire.ThreadTurnsListResponse) (appwire.ThreadTurnsListResponse, error) {
		return response, nil
	}, options)
	if err != nil {
		return appwire.ThreadTurnsListResponse{}, err
	}
	return candidates.History.StampPage(packed), nil
}

type compatibilityTranscriptWindowLoader struct {
	source     appsource.Source
	readParams appwire.ThreadReadParams
	read       appwire.ThreadReadResponse
	identity   appitempaging.CursorIdentity
	history    appsource.HistoryIdentity
	turns      []appwire.Turn
	cursor     string
	seen       map[string]bool
	pageCalls  int
}

func newCompatibilityTranscriptWindowLoader(
	ctx context.Context,
	source appsource.Source,
	readParams appwire.ThreadReadParams,
	read appwire.ThreadReadResponse,
) (*compatibilityTranscriptWindowLoader, error) {
	result, err := compatibilityItemCandidateResultForRead(ctx, source, readParams, read)
	if err != nil {
		return nil, err
	}
	return &compatibilityTranscriptWindowLoader{
		source: source, readParams: readParams, read: read,
		identity: result.Identity, history: result.History,
		turns: append([]appwire.Turn(nil), read.Thread.Turns...), cursor: read.OlderCursor,
		seen: make(map[string]bool),
	}, nil
}

func (l *compatibilityTranscriptWindowLoader) load(ctx context.Context, selector *appwire.ThreadTurnWindow) (transcriptWindowLoadedRange, error) {
	for {
		selected, resolved := resolveCompatibilityTurnWindow(l.turns, selector, l.cursor == "")
		if resolved {
			selectedRead := l.read
			selectedRead.Thread.Turns = selected
			selectedRead.OlderCursor = ""
			result, err := compatibilityItemCandidateResultForRead(ctx, l.source, l.readParams, selectedRead)
			if err != nil {
				return transcriptWindowLoadedRange{}, err
			}
			// The legacy page conversion reports only positioned candidates, so a
			// selected but empty turn disappears without its shell and recovery
			// metadata. Stamp the resolved selection back onto the result before
			// the packer decides what it served.
			result = normalizeTranscriptWindowLoadedResult(result, selectedRead.Thread)
			result.Identity = l.identity
			result.History = l.history
			result.Exhausted = true
			return transcriptWindowLoadedRange{Result: result, Thread: selectedRead.Thread}, nil
		}
		if l.cursor == "" || l.seen[l.cursor] || l.pageCalls >= hubCompatFetchPageLimit {
			return transcriptWindowLoadedRange{}, appwire.TranscriptItemCursorStale()
		}
		l.seen[l.cursor] = true
		page, err := l.source.ListTurns(ctx, appwire.ThreadTurnsListParams{
			Ref: l.readParams.Ref, ThreadID: l.readParams.ThreadID, Cursor: l.cursor,
			ItemsView: l.readParams.ItemsView, ItemLimit: appwire.TranscriptItemPageLimit,
		})
		l.pageCalls++
		if err != nil {
			return transcriptWindowLoadedRange{}, err
		}
		l.turns = append(append([]appwire.Turn(nil), page.Data...), l.turns...)
		l.cursor = page.NextCursor
	}
}

func resolveCompatibilityTurnWindow(turns []appwire.Turn, window *appwire.ThreadTurnWindow, exhausted bool) ([]appwire.Turn, bool) {
	if window == nil {
		return nil, false
	}
	// Selectors count logical turns, not transcript runs: an interleaved page
	// can carry a turn's fragments on both sides of another turn, and every
	// fragment of a selected turn belongs to the window.
	ids := make([]string, 0, len(turns))
	seen := make(map[string]bool, len(turns))
	for i := range turns {
		id := turns[i].ID
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	selectIDs := func(selected map[string]bool) ([]appwire.Turn, bool) {
		var out []appwire.Turn
		starts := make(map[string]bool, len(selected))
		for i := range turns {
			if !selected[turns[i].ID] {
				continue
			}
			out = append(out, turns[i])
			// A fragment that reports no earlier items is where its logical turn
			// starts on these pages. A turn selected without one continues above
			// them, so the window is not complete yet.
			if !turns[i].HasEarlierItems {
				starts[turns[i].ID] = true
			}
		}
		if len(out) == 0 {
			return []appwire.Turn{}, true
		}
		if !exhausted {
			for id := range selected {
				if !starts[id] {
					return nil, false
				}
			}
		}
		return out, true
	}
	pick := func(start, end int) ([]appwire.Turn, bool) {
		if start < 0 || start > end || end > len(ids) {
			return nil, false
		}
		selected := make(map[string]bool, end-start)
		for _, id := range ids[start:end] {
			selected[id] = true
		}
		return selectIDs(selected)
	}
	if window.Latest > 0 {
		if len(ids) < window.Latest && !exhausted {
			return nil, false
		}
		return pick(max(0, len(ids)-window.Latest), len(ids))
	}
	boundaryID := window.Turn
	if boundaryID == "" {
		boundaryID = window.Since
	}
	if boundaryID == "" && window.Before != nil {
		boundaryID = window.Before.TurnID
	}
	boundary := -1
	for i, id := range ids {
		if id == boundaryID {
			boundary = i
			break
		}
	}
	if boundary < 0 {
		return nil, false
	}
	if window.Turn != "" {
		return pick(boundary, boundary+1)
	}
	if window.Since != "" {
		return pick(boundary+1, min(len(ids), boundary+1+window.Limit))
	}
	start := max(0, boundary-window.Before.Limit)
	if boundary-start < window.Before.Limit && !exhausted {
		return nil, false
	}
	return pick(start, boundary)
}

func (o *sessionOperations) activity(ctx context.Context, p appwire.SessionActivityRequest) (appwire.SessionActivityResponse, error) {
	allowed := projectTargets(ctx)
	if allowed == nil {
		return o.readActivityPage(ctx, p)
	}
	ref, err := appwire.ParseRef(p.Ref)
	if err != nil {
		return appwire.SessionActivityResponse{}, err
	}
	allowedID := func(id string) bool {
		return allowed(appwire.Ref{SourceID: ref.SourceID, ThreadID: id}.String())
	}
	hiddenIssue := func(issue appwire.SessionActivityIssue) bool { return !allowed(issue.Ref) }
	limit := min(cmp.Or(p.Limit, 50), 200)
	p.Limit = limit
	var jobs []appwire.JobActivityJob
	var watches []appwire.SessionWatch
	var delegates []appwire.SessionDelegate
	var full appwire.SessionActivityResponse
	for {
		result, err := o.readActivityPage(ctx, p)
		if err != nil {
			return appwire.SessionActivityResponse{}, err
		}
		var info *appwire.SessionActivityContext
		var page *appwire.SessionActivityPage
		switch {
		case result.Summary != nil:
			v := result.Summary
			info = &v.Context
			v.Issues = slices.DeleteFunc(v.Issues, hiddenIssue)
			// Only direct job counts exclude other owners. Even session watches
			// can be held by children. Keep unproven totals unknown rather than
			// scanning activity journals to answer a summary request.
			v.Delegates, v.Watches = appwire.SessionActivityCounts{}, appwire.SessionActivityCounts{}
			v.ActiveDelegatePrefix, v.RefreshPending = nil, false
			if v.Scope != appwire.SessionActivityScopeSession {
				v.Jobs = appwire.SessionActivityCounts{}
			}
		case result.Jobs != nil:
			v := result.Jobs
			info, page = &v.Context, &v.Page
			for _, job := range v.Jobs {
				if managerJobAllowed(allowed, p.Ref, job) {
					jobs = append(jobs, job)
				}
			}
			v.Jobs = jobs
		case result.Watches != nil:
			v := result.Watches
			info, page = &v.Context, &v.Page
			for _, watch := range v.Watches {
				if allowed(watch.OwnerRef) && allowed(watch.SourceRef) && allowed(watch.ReceiverRef) {
					watches = append(watches, watch)
				}
			}
			v.Watches = watches
		case result.Delegates != nil:
			v := result.Delegates
			info, page = &v.Context, &v.Page
			for _, d := range v.Delegates {
				if !allowed(d.OwnerRef) || !allowed(d.ChildRef) {
					continue
				}
				if !allowed(d.RootRef) {
					d.RootRef, d.ParentDelegateID = "", ""
				}
				d.DrainHeldBySubagents, d.RunningSubagentCount = false, 0
				delegates = append(delegates, d)
			}
			v.Delegates = delegates
		}
		if !allowed(info.Ref) || !allowedID(info.SessionID) {
			return appwire.SessionActivityResponse{}, appwire.InvalidRequest("activity session is not confirmed in this project")
		}
		if !allowed(info.RootRef) || info.ParentRef != "" && !allowed(info.ParentRef) || slices.ContainsFunc(info.Ancestors, func(a appwire.SessionActivityAncestor) bool {
			return !allowed(a.Ref) || !allowedID(a.SessionID)
		}) {
			info.RootRef, info.ParentRef, info.DelegateID, info.DelegateName = "", "", "", ""
			info.Ancestors, info.AncestryKnown = nil, false
		}
		if page == nil {
			return result, nil
		}
		if len(page.Issues) != 0 {
			page.Issues = slices.DeleteFunc(page.Issues, hiddenIssue)
			page.Complete = len(page.Issues) == 0 && page.NextCursor == ""
		}
		// Source cursors encode the last row's identity. Fill only the remaining
		// slots, then look ahead so a hidden tail never yields a continuation.
		n := len(jobs) + len(watches) + len(delegates)
		if n > limit {
			return full, nil
		}
		if page.NextCursor == "" {
			return result, nil
		}
		if page.NextCursor == p.Cursor {
			return appwire.SessionActivityResponse{}, appwire.SessionActivityCursorStale()
		}
		if n == limit && p.Limit != 0 {
			full = result
		}
		p.Cursor, p.Limit = page.NextCursor, limit-n
	}
}

func (o *sessionOperations) readActivityPage(ctx context.Context, p appwire.SessionActivityRequest) (appwire.SessionActivityResponse, error) {
	var result appwire.SessionActivityResponse
	switch p.Resource {
	case appwire.SessionActivityResourceSummary:
		v, err := readSessionActivity(ctx, o.cfg, o.sources, p.Ref, func(s appsource.Source) (appwire.SessionActivitySummary, error) {
			return s.ThreadActivityRead(ctx, appwire.SessionActivityReadParams{Ref: p.Ref, Scope: p.Scope})
		}, func(e hubcore.PastEntry) (appwire.SessionActivitySummary, error) {
			return loadRetainedActivitySummary(ctx, e, p)
		})
		result.Summary = &v
		return result, err
	case appwire.SessionActivityResourceDelegates:
		v, err := readSessionActivity(ctx, o.cfg, o.sources, p.Ref, func(s appsource.Source) (appwire.SessionDelegatesResponse, error) {
			return s.ThreadDelegatesList(ctx, appwire.SessionActivityListParams{Ref: p.Ref, Scope: p.Scope, Cursor: p.Cursor, Limit: p.Limit})
		}, func(e hubcore.PastEntry) (appwire.SessionDelegatesResponse, error) {
			return loadRetainedActivityDelegates(ctx, e, p)
		})
		result.Delegates = &v
		return result, err
	case appwire.SessionActivityResourceJobs:
		v, err := readSessionActivity(ctx, o.cfg, o.sources, p.Ref, func(s appsource.Source) (appwire.SessionJobsResponse, error) {
			return s.ThreadJobsList(ctx, appwire.SessionActivityListParams{Ref: p.Ref, Scope: p.Scope, Cursor: p.Cursor, Limit: p.Limit})
		}, func(e hubcore.PastEntry) (appwire.SessionJobsResponse, error) {
			return loadRetainedActivityJobs(ctx, e, p)
		})
		result.Jobs = &v
		return result, err
	case appwire.SessionActivityResourceWatches:
		v, err := readSessionActivity(ctx, o.cfg, o.sources, p.Ref, func(s appsource.Source) (appwire.SessionWatchesResponse, error) {
			return s.ThreadWatchesList(ctx, appwire.SessionActivityListParams{Ref: p.Ref, Scope: p.Scope, Cursor: p.Cursor, Limit: p.Limit})
		}, func(e hubcore.PastEntry) (appwire.SessionWatchesResponse, error) {
			return loadRetainedActivityWatches(ctx, e, p)
		})
		result.Watches = &v
		return result, err
	}
	return result, appwire.InvalidParams("unsupported activity resource")
}

func retainedActivityParams(e hubcore.PastEntry, p appwire.SessionActivityRequest) appwire.SessionActivityListParams {
	return appwire.SessionActivityListParams{Ref: appwire.Ref{SourceID: "local", ThreadID: e.Row().ID}.String(), Scope: p.Scope, Cursor: p.Cursor, Limit: p.Limit}
}
func loadRetainedActivitySummary(ctx context.Context, e hubcore.PastEntry, p appwire.SessionActivityRequest) (appwire.SessionActivitySummary, error) {
	row := e.Row()
	return agent.LoadSessionActivitySummary(ctx, e.StateDir, row.ID, appwire.SessionActivityReadParams{Ref: appwire.Ref{SourceID: "local", ThreadID: row.ID}.String(), Scope: p.Scope})
}
func loadRetainedActivityDelegates(ctx context.Context, e hubcore.PastEntry, p appwire.SessionActivityRequest) (appwire.SessionDelegatesResponse, error) {
	return agent.LoadSessionActivityDelegates(ctx, e.StateDir, e.Row().ID, retainedActivityParams(e, p))
}
func loadRetainedActivityJobs(ctx context.Context, e hubcore.PastEntry, p appwire.SessionActivityRequest) (appwire.SessionJobsResponse, error) {
	return agent.LoadSessionActivityJobs(ctx, e.StateDir, e.Row().ID, retainedActivityParams(e, p))
}
func loadRetainedActivityWatches(ctx context.Context, e hubcore.PastEntry, p appwire.SessionActivityRequest) (appwire.SessionWatchesResponse, error) {
	return agent.LoadSessionActivityWatches(ctx, e.StateDir, e.Row().ID, retainedActivityParams(e, p))
}

func (o *sessionOperations) taskInstance(ctx context.Context, ref string) (string, error) {
	read, err := o.read(ctx, appwire.ThreadReadParams{Ref: ref}, false)
	if err != nil {
		return "", err
	}
	if read.Thread.Evener.Ref != ref {
		return "", appwire.SessionUnavailable("task owner identity unavailable")
	}
	return read.Thread.Evener.InstanceID, nil
}

func (o *sessionOperations) tasks(ctx context.Context, p appwire.SessionTasksRequest) (appwire.SessionTasksResponse, error) {
	var result appwire.SessionTasksResponse
	first, err := o.taskInstance(ctx, p.Ref)
	if err != nil {
		return result, err
	}
	full, err := hubTasksList(ctx, o.cfg, o.sources, appwire.TaskListParams{Ref: p.Ref})
	if err != nil {
		return result, err
	}
	last, err := o.taskInstance(ctx, p.Ref)
	if err != nil {
		return result, err
	}
	if first == "" || last == "" || first != last {
		if p.Offset > 0 || p.Snapshot != "" {
			return result, appwire.SessionTaskSnapshotChanged()
		}
		return result, appwire.SessionUnavailable("task snapshot unavailable; retry from offset 0")
	}
	if full.Data == nil {
		if p.Offset > 0 || p.Snapshot != "" {
			return result, appwire.SessionTaskSnapshotChanged()
		}
		return result, nil
	}
	identity := struct {
		Ref        string
		InstanceID string
		Data       []appwire.Task
	}{p.Ref, first, full.Data}
	raw, err := json.Marshal(identity)
	if err != nil {
		return result, err
	}
	sum := sha256.Sum256(raw)
	result.Snapshot = hex.EncodeToString(sum[:])
	if p.Snapshot != "" && p.Snapshot != result.Snapshot {
		return appwire.SessionTasksResponse{}, appwire.SessionTaskSnapshotChanged()
	}
	result.Data = []appwire.Task{}
	limit := p.Limit
	if limit == 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if p.Offset >= len(full.Data) {
		return result, nil
	}
	// A nonempty data array differs from the empty envelope only by the
	// encoded task values and the commas between them. NextOffset is set
	// after this cutoff, just as in the accumulated-response encoding.
	empty, err := json.Marshal(result)
	if err != nil {
		return appwire.SessionTasksResponse{}, err
	}
	pageBytes := len(empty)
	end := min(len(full.Data), p.Offset+limit)
	for i := p.Offset; i < end; i++ {
		encoded, e := json.Marshal(full.Data[i])
		if e != nil {
			return appwire.SessionTasksResponse{}, e
		}
		nextBytes := pageBytes + len(encoded)
		if len(result.Data) > 0 {
			nextBytes++ // comma between task objects
		}
		if nextBytes > managerTaskPageMaxJSONBytes {
			if len(result.Data) == 0 {
				return appwire.SessionTasksResponse{}, appwire.InvalidRequest("task exceeds bounded result; read the task on its owning session")
			}
			break
		}
		result.Data = append(result.Data, full.Data[i])
		pageBytes = nextBytes
	}
	if next := p.Offset + len(result.Data); next < len(full.Data) {
		result.NextOffset = &next
	}
	return result, nil
}

func managerReadWithinCap(response appwire.SessionOperationResponse) error {
	raw, err := json.Marshal(response)
	if err != nil {
		return err
	}
	if len(raw) > managerReadMaxJSONBytes {
		return appwire.InvalidRequest("Manager read exceeds bounded result; no data returned")
	}
	return nil
}

// fitManagerReadUnderCap measures the completed Manager response and, when it
// exceeds the cap while carrying per-call ask evidence, retries with those call
// lists omitted (#6323).
//
// This belongs on the finished response, not inside a packer: a Manager read
// reaches the cap through the window packer, the saved-history packer and the
// continuation path, and only the completed response is common to all three.
// The evidence is optional metadata; the reply, its turn links, its legacy
// count, its paging cursor and every envelope field are what the reader asked
// for, so those stay. The daemon's own read has a wider soft limit and is not
// trimmed here.
// managerReadFitUnderCap fits the response and reports the cap refusal. An
// ordinary under-cap read is serialized once; only a response that actually
// overran is serialized again to check the stripped copy.
func managerReadFitUnderCap(response appwire.SessionOperationResponse) (appwire.SessionOperationResponse, error) {
	raw, err := json.Marshal(response)
	if err != nil {
		return response, err
	}
	if len(raw) <= managerReadMaxJSONBytes {
		return response, nil
	}
	if !responseCarriesResolvedAskCalls(response) {
		return response, appwire.InvalidRequest("Manager read exceeds bounded result; no data returned")
	}
	// Mutate copies rather than rebuilding the structs field by field: a
	// hand-copied envelope silently drops every field a later reader adds.
	trimmed := response
	// Only the turns route can carry transcript items on a Manager read:
	// SessionOperationRequest.Validate refuses Read.IncludeTurns
	// (appwire/session_tools.go), so a status read has no items to strip and a
	// transcript read that fits the cap arrives as Turns. Stripping a Read
	// would be trimming a shape Invoke cannot produce.
	if trimmed.Turns != nil {
		turns := *trimmed.Turns
		turns.Data = stripResolvedAskCallsFromThread(appwire.Thread{Turns: turns.Data}).Turns
		trimmed.Turns = &turns
	}
	if err := managerReadWithinCap(trimmed); err != nil {
		return trimmed, err
	}
	return trimmed, nil
}

// stripResolvedAskCallsFromThread returns the thread with every call list
// omitted, leaving each item's other fields — text, turn links, legacy count —
// untouched. The turns and items are copied so the caller's canonical items
// keep their full stamps.
func stripResolvedAskCallsFromThread(thread appwire.Thread) appwire.Thread {
	// Copy once, and only for a turn that actually carries a list: a page can
	// exceed the cap because of one reply, and copying every other turn's items
	// would do work the strip cannot change.
	copied := false
	var turns []appwire.Turn
	for i := range thread.Turns {
		if !turnCarriesResolvedAskCalls(thread.Turns[i]) {
			continue
		}
		if !copied {
			copied = true
			turns = make([]appwire.Turn, len(thread.Turns))
			copy(turns, thread.Turns)
		}
		items := make([]appwire.ThreadItem, len(thread.Turns[i].Items))
		copy(items, thread.Turns[i].Items)
		for j := range items {
			items[j] = boundTranscriptItemStamp(items[j], 0)
		}
		turns[i].Items = items
	}
	if !copied {
		return thread
	}
	thread.Turns = turns
	return thread
}

// turnCarriesResolvedAskCalls reports whether any item in turn has a call list
// the strip would remove.
func turnCarriesResolvedAskCalls(turn appwire.Turn) bool {
	for i := range turn.Items {
		observation := turn.Items[i].Observation
		if observation != nil && len(observation.ResolvedAskCalls) > 0 {
			return true
		}
	}
	return false
}

func responseCarriesResolvedAskCalls(response appwire.SessionOperationResponse) bool {
	// Only the turns route is examined, because it is the only route the fitter
	// strips: Validate refuses Read.IncludeTurns, so a status read carries no
	// items and a transcript read arrives as Turns. Checking a route the strip
	// cannot touch would accept a retry that cannot change the page.
	if response.Turns != nil {
		for _, turn := range response.Turns.Data {
			for _, item := range turn.Items {
				if item.Observation != nil && len(item.Observation.ResolvedAskCalls) > 0 {
					return true
				}
			}
		}
	}
	return false
}
