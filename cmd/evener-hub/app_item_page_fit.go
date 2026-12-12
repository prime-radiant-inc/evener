package hub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"unicode/utf8"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/internal/appitempaging"
)

const (
	transcriptRPCResultSoftLimit                = 1 << 20
	transcriptWindowDefaultPreviewBytes         = 2 << 10
	transcriptWindowDefaultMessageBytes         = 8 << 10
	transcriptWindowDefaultItemLimit            = 10
	transcriptWindowCursorLineLimit             = 10
	transcriptWindowDefaultBudgetBytes          = 192 << 10
	transcriptWindowBudgetFloorBytes            = 16 << 10
	transcriptWindowMeasuredEnvelopeMarginBytes = 32 << 10
	transcriptWindowMaximumContentBudget        = managerReadMaxJSONBytes - transcriptWindowMeasuredEnvelopeMarginBytes
	// transcriptReadStampLimitBytes bounds the per-call resolution stamp any
	// bounded read carries (#6323). The stamp names the ask_user calls
	// admission consumed, and a pending set can hold thousands of them: one
	// short fenced reply carrying a 4,000-call stamp measured 392,912 bytes
	// against the 256 KiB Manager cap, so the read was refused outright at any
	// item limit. A healthy stamp is a few dozen bytes, so this limit is
	// generous by orders of magnitude while keeping metadata from displacing
	// the reply text it belongs to.
	transcriptReadStampLimitBytes = 8 << 10
)

// transcriptTurnMarshal encodes the transcript turns the page fitter measures.
// It is a variable so a test can count one fit's encodings and prove the fitter
// reuses a turn's size instead of re-encoding every probed window.
var transcriptTurnMarshal = json.Marshal

// transcriptWindowMarshal encodes one window turn or one window page. It is a
// variable so a test can count a fit's window encodings and prove per-turn
// sizes are reused instead of re-encoding every probed window.
var transcriptWindowMarshal = json.Marshal

// transcriptItemTurnKey names an item-page turn by the candidate range that
// built it. Candidate positions are immutable and unique inside the fit's
// slice, so the range determines the turn's bytes; the stripped flag separates
// the omit-stamps retry, which encodes the same range differently.
type transcriptItemTurnKey struct {
	turnID   string
	first    appwire.ThreadItemPosition
	last     appwire.ThreadItemPosition
	stripped bool
}

func transcriptItemTurnKeyOf(turn appwire.Turn, stripped bool) (transcriptItemTurnKey, bool) {
	if len(turn.Items) == 0 || turn.Items[0].Position == nil || turn.Items[len(turn.Items)-1].Position == nil {
		return transcriptItemTurnKey{}, false
	}
	return transcriptItemTurnKey{
		turnID:   turn.ID,
		first:    *turn.Items[0].Position,
		last:     *turn.Items[len(turn.Items)-1].Position,
		stripped: stripped,
	}, true
}

// transcriptTurnSizeCache reuses the encoded lengths one fit computation has
// already measured. The item-page fit probes several windows of the same
// immutable candidate slice, and a turn's bytes depend only on the candidates
// that built it, so a later window measures the turn from the recorded size
// instead of encoding it again. The fit's enrich callback runs before a page
// is measured, so the recorded size is the enriched one; enrichment must
// derive each turn's bytes from the turn itself, not from the window that
// carries it.
type transcriptTurnSizeCache struct {
	sizes map[transcriptItemTurnKey]int
}

func (c *transcriptTurnSizeCache) turnSize(key transcriptItemTurnKey, turn appwire.Turn) (int, error) {
	if size, ok := c.sizes[key]; ok {
		return size, nil
	}
	encoded, err := transcriptTurnMarshal(turn)
	if err != nil {
		return 0, err
	}
	if c.sizes == nil {
		c.sizes = make(map[transcriptItemTurnKey]int)
	}
	c.sizes[key] = len(encoded)
	return len(encoded), nil
}

// transcriptTurnsSize returns len(json.Marshal(turns)). encoding/json encodes
// an array as its bracketed elements separated by commas, and encodes one
// element identically alone, so the page length is the sum of its turn lengths
// plus one separator per turn and two brackets.
func transcriptTurnsSize(cache *transcriptTurnSizeCache, turns []appwire.Turn, keys []transcriptItemTurnKey) (int, error) {
	if len(turns) == 0 {
		return len("[]"), nil
	}
	total := 1 + len(turns)
	for i := range turns {
		size, err := cache.turnSize(keys[i], turns[i])
		if err != nil {
			return 0, err
		}
		total += size
	}
	return total, nil
}

// transcriptItemTurnsSize measures one item-page window. A turn whose items
// carry no position encodes the page whole, which is the size the fitted page
// was measured by before per-turn sizes were reused.
func transcriptItemTurnsSize(cache *transcriptTurnSizeCache, turns []appwire.Turn, stripped bool) (int, error) {
	keys := make([]transcriptItemTurnKey, len(turns))
	for i := range turns {
		key, ok := transcriptItemTurnKeyOf(turns[i], stripped)
		if !ok {
			encoded, err := transcriptTurnMarshal(turns)
			return len(encoded), err
		}
		keys[i] = key
	}
	return transcriptTurnsSize(cache, turns, keys)
}

// transcriptWindowTurnState names what a window trim probe can change about a
// served turn. The fit rewrites item bodies, fetch cursors, and item truncation
// between probes, and an item body only ever shrinks to nothing, so its
// presence stands in for its bytes: every other field comes from the prepared
// turn or from enrichment, which is a function of the turn.
type transcriptWindowTurnState struct {
	items []transcriptWindowItemState
}

type transcriptWindowItemState struct {
	fetchCursor string
	truncated   bool
	inFlight    bool
	hasBody     bool
	// stampCalls separates the per-call resolution stamps a read bounded at its
	// limit from the stamp-free copy the omit-stamps retry builds.
	stampCalls int
}

func transcriptWindowTurnStateOf(turn appwire.Turn) transcriptWindowTurnState {
	state := transcriptWindowTurnState{items: make([]transcriptWindowItemState, len(turn.Items))}
	for i := range turn.Items {
		item := &turn.Items[i]
		state.items[i] = transcriptWindowItemState{
			fetchCursor: item.FetchCursor, truncated: item.Truncated, inFlight: item.InFlight,
			hasBody: transcriptWindowItemHasBody(*item), stampCalls: transcriptWindowItemStampCalls(*item),
		}
	}
	return state
}

func transcriptWindowItemStampCalls(item appwire.ThreadItem) int {
	if item.Observation == nil {
		return 0
	}
	return len(item.Observation.ResolvedAskCalls)
}

func (s transcriptWindowTurnState) matches(turn appwire.Turn) bool {
	// A recorded state always came from a turn without an elision record, so a
	// turn that now carries one cannot match it.
	if turn.Elision != nil || len(s.items) != len(turn.Items) {
		return false
	}
	for i := range turn.Items {
		item, cached := &turn.Items[i], &s.items[i]
		if cached.fetchCursor != item.FetchCursor || cached.truncated != item.Truncated ||
			cached.inFlight != item.InFlight || cached.hasBody != transcriptWindowItemHasBody(*item) ||
			cached.stampCalls != transcriptWindowItemStampCalls(*item) {
			return false
		}
	}
	return true
}

// transcriptWindowTurnSizeCache reuses the encoded length of a turn the fit has
// already measured in the same state. A window fit rebuilds and re-measures the
// turns it keeps on every trim probe, and the state records every field the
// probe varies, so a hit returns the exact length encoding/json would produce.
// A turn that carries an elision record is measured every probe: the record
// depends on which items the page already withheld, so it changes with the trim
// window and is not keyed here.
type transcriptWindowTurnSizeCache struct {
	entries map[string][]transcriptWindowCachedTurnSize
}

type transcriptWindowCachedTurnSize struct {
	state transcriptWindowTurnState
	size  int
}

func (c *transcriptWindowTurnSizeCache) turnSize(turn appwire.Turn) (int, error) {
	for _, cached := range c.entries[turn.ID] {
		if cached.state.matches(turn) {
			return cached.size, nil
		}
	}
	encoded, err := transcriptWindowMarshal(turn)
	if err != nil {
		return 0, err
	}
	if turn.Elision == nil {
		if c.entries == nil {
			c.entries = make(map[string][]transcriptWindowCachedTurnSize)
		}
		c.entries[turn.ID] = append(c.entries[turn.ID], transcriptWindowCachedTurnSize{
			state: transcriptWindowTurnStateOf(turn), size: len(encoded),
		})
	}
	return len(encoded), nil
}

type transcriptWindowContinuationDirection string

const (
	transcriptWindowContinuationBackward transcriptWindowContinuationDirection = "backward"
	transcriptWindowContinuationForward  transcriptWindowContinuationDirection = "forward"
)

// transcriptWindowContinuation is the cursor-minting boundary between the
// content packer and the view owner. TurnID names the first withheld turn for
// reporting. A forward Position names the first withheld item; a backward
// Position names the first served item as its exclusive boundary.
type transcriptWindowContinuation struct {
	Direction        transcriptWindowContinuationDirection
	TurnID           string
	AnchorTurnID     string
	Position         appwire.ThreadItemPosition
	Version          uint64
	EmptyRangeDigest string
	ResumeWindow     *appwire.ThreadTurnWindow
}

// transcriptWindowPackOptions keeps cursor encoding and view identity outside
// the content packer. Both read response wrappers pass this same shape into the
// one generic packItemCandidates implementation.
type transcriptWindowPackOptions struct {
	Params    appwire.ThreadWindowParams
	ItemLimit int
	AppliedBy string
	// StructuredFollowUpParams, when set, makes the packer reserve room for the
	// thread/turns response envelope: a windowed page can be served as a turns
	// page, whose per-turn and page-level cursors each add a recovery follow-up.
	// The content budget alone cannot see those follow-ups, so a page whose
	// content fits can still overflow the Manager response cap.
	StructuredFollowUpParams *appwire.ThreadTurnsListParams
	// fetchTokens lets a store-backed view owner assign the non-reused retained
	// entry token each fetch cursor carries.
	fetchTokens *transcriptWindowFetchTokens
	// JournalTarget names the saved session whose index answered this page. A
	// saved read can name a journal the requested ref does not, so the retained
	// entry records it and a later fetch opens that journal instead of
	// re-resolving the ref alone.
	JournalTarget          string
	CanonicalizeCandidates func([]appitempaging.TranscriptItemCandidate) ([]appitempaging.TranscriptItemCandidate, error)
	// RetainCanonicalItem atomically chooses the retained encoding of a
	// candidate the page may serve, before its preview is bounded. Two
	// concurrent first reads that canonicalized the same item version
	// differently then converge on one encoding, so the preview and the fetch
	// cursor minted beside it describe the same canonical item.
	RetainCanonicalItem    func(appitempaging.TranscriptItemCandidate) (appitempaging.TranscriptItemCandidate, error)
	MintFetchCursor        func(appitempaging.TranscriptItemCandidate, string) (string, error)
	RetainFetchItem        func(string, appitempaging.TranscriptItemCandidate) error
	MintContinuationCursor func(transcriptWindowContinuation) (string, error)
	// turnSizes, contentSizes, and strippedContentSizes reuse exact turn
	// lengths across the fit's trim probes. transcriptWindowOptionsFor creates
	// one set per fit; a nil cache measures every turn whole, which is the
	// uncached reference behavior a test compares the cached fit against.
	turnSizes            *transcriptWindowTurnSizeCache
	contentSizes         *transcriptWindowTurnSizeCache
	strippedContentSizes *transcriptWindowTurnSizeCache
}

const (
	transcriptWindowAppliedByServingDaemon = "serving-daemon"
	transcriptWindowAppliedByHubCompat     = "hub-compat"
	transcriptWindowAppliedBySavedIndex    = "saved-index"
)

func normalizeTranscriptWindowItemLimit(window *appwire.ThreadTurnWindow, requested int, itemsView string) (int, error) {
	if window != nil && requested == 0 {
		requested = appwire.ThreadWindowItemLimitDefault
	}
	return appwire.NormalizeTranscriptItemLimitForView(requested, itemsView)
}

func transcriptWindowOptionsFor(
	result transcriptItemCandidateResult,
	params appwire.ThreadWindowParams,
	itemLimit int,
	appliedBy string,
	fetchOrigin appitempaging.FetchCursorOrigin,
) transcriptWindowPackOptions {
	identity := transcriptWindowCursorIdentity(result.Identity, params, itemLimit)
	return transcriptWindowPackOptions{
		Params: params, ItemLimit: itemLimit, AppliedBy: appliedBy,
		turnSizes:            &transcriptWindowTurnSizeCache{},
		contentSizes:         &transcriptWindowTurnSizeCache{},
		strippedContentSizes: &transcriptWindowTurnSizeCache{},
		fetchTokens:          &transcriptWindowFetchTokens{identity: identity},
		MintFetchCursor: func(candidate appitempaging.TranscriptItemCandidate, token string) (string, error) {
			fetchIdentity := identity
			fetchIdentity.ProjectionVersion = appitempaging.TranscriptItemProjectionVersion
			return appitempaging.EncodeFetchCursor(fetchIdentity, appitempaging.FetchCursor{
				Position: candidate.Position, ItemVersion: candidate.Item.Version, Origin: fetchOrigin, Token: token,
			})
		},
		MintContinuationCursor: func(continuation transcriptWindowContinuation) (string, error) {
			direction := appitempaging.WindowCursorDirectionBackward
			if continuation.Direction == transcriptWindowContinuationForward {
				direction = appitempaging.WindowCursorDirectionForward
			}
			return appitempaging.EncodeWindowCursor(identity, direction, appitempaging.WindowCursor{
				AnchorTurnID: continuation.AnchorTurnID, Position: continuation.Position, ItemVersion: continuation.Version,
				EmptyRangeDigest: continuation.EmptyRangeDigest, ResumeWindow: continuation.ResumeWindow,
			})
		},
	}
}

func transcriptWindowCursorIdentity(identity appitempaging.CursorIdentity, params appwire.ThreadWindowParams, itemLimit int) appitempaging.CursorIdentity {
	identity.Incarnation = params.ViewIncarnation(identity.Incarnation, itemLimit)
	return identity
}

// transcriptTurnsListParamsFromRead projects a thread/read request into the
// thread/turns request a page consumer holds. A windowed read page is also a
// turns page, because turns serves its first page from read, so measuring that
// consumer's envelope keeps the read packer from serving a page the turns
// operation cannot return.
func transcriptTurnsListParamsFromRead(params appwire.ThreadReadParams) appwire.ThreadTurnsListParams {
	return appwire.ThreadTurnsListParams{
		ThreadContentParams: params.ThreadContentParams,
		ThreadID:            params.ThreadID,
		Ref:                 params.Ref,
		ItemsView:           params.ItemsView,
		ItemLimit:           params.ItemLimit,
		ThreadWindowParams:  params.ThreadWindowParams,
	}
}

// configureTranscriptWindowResponseFit makes a windowed page budget the
// thread/turns envelope its consumer receives. Every production window packer
// that can serve a turns page uses it.
func configureTranscriptWindowResponseFit(options *transcriptWindowPackOptions, params appwire.ThreadTurnsListParams) {
	fitParams := params
	options.StructuredFollowUpParams = &fitParams
}

// transcriptWindowStructuredPageSize measures a packed page as the thread/turns
// response a consumer receives, recovery follow-ups included. The fixed envelope
// margin covers the actor and response shell; a follow-up repeats the request
// shape for every cursor-bearing turn and can outgrow that margin on a page
// whose content alone fits.
func transcriptWindowStructuredPageSize(
	page appwire.ThreadTurnsListResponse,
	params appwire.ThreadTurnsListParams,
) (int, error) {
	versioned := appwire.HistoryTurnsResponse(page)
	encoded, err := json.Marshal(appwire.SessionOperationResponse{
		Turns:     &versioned,
		FollowUps: transcriptReadFollowUps(params, page),
	})
	if err != nil {
		return 0, fmt.Errorf("marshal transcript window page: %w", err)
	}
	return len(encoded), nil
}

// spendTranscriptWindowCursor selects the remaining candidates of one turn from
// an intra-turn continuation. Position slicing orders physical positions, which
// a reopened turn's fragments do not order like the logical turns, so a
// whole-turn continuation never reaches here: the resolver keeps its loaded
// logical range instead. Forward cursors name the first withheld item and are
// inclusive. Backward cursors name the first served item and are exclusive.
func spendTranscriptWindowCursor(result transcriptItemCandidateResult, params appwire.ThreadWindowParams, itemLimit int, encoded string) (transcriptItemCandidateResult, error) {
	identity := transcriptWindowCursorIdentity(result.Identity, params, itemLimit)
	candidates := result.Candidates.Candidates
	cursor, err := appitempaging.DecodeWindowCursor(encoded, identity, appitempaging.WindowCursorDirectionForward)
	if err == nil {
		if err := appitempaging.ValidateWindowCursorBoundary(candidates, cursor); err != nil {
			return transcriptItemCandidateResult{}, err
		}
		first := len(candidates)
		boundaryTurnID := ""
		for i := range candidates {
			if appitempaging.ComparePosition(candidates[i].Position, cursor.Position) >= 0 {
				first = i
				boundaryTurnID = candidates[i].TurnID
				break
			}
		}
		selected := append([]appitempaging.TranscriptItemCandidate(nil), candidates[first:]...)
		turnScoped := false
		for _, candidate := range candidates[:first] {
			if candidate.TurnID != boundaryTurnID {
				continue
			}
			selected = slices.DeleteFunc(selected, func(candidate appitempaging.TranscriptItemCandidate) bool {
				return candidate.TurnID != boundaryTurnID
			})
			turnScoped = true
			break
		}
		result.Candidates = appitempaging.TranscriptItemWindow{Candidates: selected}
		if turnScoped {
			result.TurnIDs = []string{boundaryTurnID}
		} else {
			result.TurnIDs, err = continuationTurnIDs(result, boundaryTurnID, transcriptWindowContinuationForward)
			if err != nil {
				return transcriptItemCandidateResult{}, err
			}
			selected = candidatesForTurnIDs(candidates, result.TurnIDs)
			result.Candidates = appitempaging.TranscriptItemWindow{Candidates: selected}
		}
		result.Exhausted = result.WithheldTurns == 0
		return result, nil
	}
	if params.TurnWindow == nil || (params.TurnWindow.Latest == 0 && params.TurnWindow.Before == nil) {
		return transcriptItemCandidateResult{}, err
	}
	cursor, err = appitempaging.DecodeWindowCursor(encoded, identity, appitempaging.WindowCursorDirectionBackward)
	if err != nil {
		return transcriptItemCandidateResult{}, err
	}
	if err := appitempaging.ValidateWindowCursorBoundary(candidates, cursor); err != nil {
		return transcriptItemCandidateResult{}, err
	}
	if len(result.TurnIDs) == 0 {
		result.Candidates = appitempaging.TranscriptItemWindow{
			Candidates: appitempaging.CandidatesBefore(candidates, cursor.Position, len(candidates)),
		}
		result.Exhausted = result.WithheldTurns == 0
		return result, nil
	}
	boundaryTurnID := ""
	for _, candidate := range candidates {
		if candidate.Position == cursor.Position {
			boundaryTurnID = candidate.TurnID
			break
		}
	}
	turnIDs, err := continuationTurnIDs(result, boundaryTurnID, transcriptWindowContinuationBackward)
	if err != nil {
		return transcriptItemCandidateResult{}, err
	}
	selected := candidatesForTurnIDs(candidates, turnIDs)
	result.Candidates = appitempaging.TranscriptItemWindow{Candidates: selected}
	result.TurnIDs = turnIDs
	result.Exhausted = result.WithheldTurns == 0
	return result, nil
}

func continuationTurnIDs(
	result transcriptItemCandidateResult,
	boundaryTurnID string,
	direction transcriptWindowContinuationDirection,
) ([]string, error) {
	turnIDs := result.TurnIDs
	if len(turnIDs) == 0 {
		seen := make(map[string]bool)
		for _, candidate := range result.Candidates.Candidates {
			if candidate.TurnID == "" || seen[candidate.TurnID] {
				continue
			}
			seen[candidate.TurnID] = true
			turnIDs = append(turnIDs, candidate.TurnID)
		}
	}
	boundaryIndex := slices.Index(turnIDs, boundaryTurnID)
	if boundaryIndex < 0 {
		return nil, appwire.TranscriptItemCursorStale()
	}
	if direction == transcriptWindowContinuationBackward {
		return append([]string(nil), turnIDs[:boundaryIndex]...), nil
	}
	return append([]string(nil), turnIDs[boundaryIndex:]...), nil
}

func candidatesForTurnIDs(
	candidates []appitempaging.TranscriptItemCandidate,
	turnIDs []string,
) []appitempaging.TranscriptItemCandidate {
	selectedTurns := make(map[string]bool, len(turnIDs))
	for _, turnID := range turnIDs {
		selectedTurns[turnID] = true
	}
	selected := make([]appitempaging.TranscriptItemCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		if selectedTurns[candidate.TurnID] {
			selected = append(selected, candidate)
		}
	}
	return selected
}

type packItemCandidatesOptions struct {
	requestedLimit int
	window         *transcriptWindowPackOptions
	// itemsView selects the view-aware default and maximum. The empty view
	// keeps the legacy 40-item contract.
	itemsView string
	// canonicalizeCandidates runs exactly once over the candidate slice before
	// any size probe. Image and turn enrichment belongs here: a probe that
	// re-enriched would reread mutable image files on every binary-search
	// step.
	canonicalizeCandidates func([]appitempaging.TranscriptItemCandidate) ([]appitempaging.TranscriptItemCandidate, error)
}

type transcriptWindowCandidateTurn struct {
	turn       appwire.Turn
	candidates []appitempaging.TranscriptItemCandidate
}

func transcriptWindowCandidateTurns(
	result transcriptItemCandidateResult,
	candidates []appitempaging.TranscriptItemCandidate,
) []transcriptWindowCandidateTurn {
	candidatesByTurn := make(map[string][]appitempaging.TranscriptItemCandidate)
	fallbackShells := make([]appwire.Turn, 0)
	for _, candidate := range candidates {
		if len(candidatesByTurn[candidate.TurnID]) == 0 {
			fallbackShells = append(fallbackShells, candidate.Turn)
		}
		candidatesByTurn[candidate.TurnID] = append(candidatesByTurn[candidate.TurnID], candidate)
	}

	shells := make([]appwire.Turn, 0, len(result.TurnShells)+len(fallbackShells))
	seenShell := make(map[string]bool, len(result.TurnShells)+len(fallbackShells))
	for _, turn := range slices.Concat(result.TurnShells, fallbackShells) {
		if turn.ID == "" || seenShell[turn.ID] {
			continue
		}
		shells = append(shells, turn)
		seenShell[turn.ID] = true
	}
	shells = appitempaging.PreserveSelectedTurnShells(shells, result.TurnIDs)

	turns := make([]transcriptWindowCandidateTurn, 0, len(shells))
	for _, shell := range shells {
		turns = append(turns, transcriptWindowCandidateTurn{
			turn: shell, candidates: candidatesByTurn[shell.ID],
		})
	}
	return turns
}

func emptyTranscriptWindowDigest(result transcriptItemCandidateResult) (string, error) {
	turns := transcriptWindowCandidateTurns(result, result.Candidates.Candidates)
	shells := make([]appwire.Turn, len(turns))
	for index, turn := range turns {
		if len(turn.candidates) != 0 {
			return "", errors.New("empty transcript window digest includes positioned candidates")
		}
		shell := appwire.CloneTurn(turn.turn)
		shell.Items = nil
		shell.Elision = nil
		shells[index] = shell
	}
	encoded, err := json.Marshal(shells)
	if err != nil {
		return "", fmt.Errorf("marshal empty transcript window shells: %w", err)
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

func transcriptWindowBoundaryCandidate(
	turns []transcriptWindowCandidateTurn,
	start int,
	end int,
) (appitempaging.TranscriptItemCandidate, error) {
	for index := start; index < end; index++ {
		if len(turns[index].candidates) > 0 {
			return turns[index].candidates[0], nil
		}
	}
	return appitempaging.TranscriptItemCandidate{}, errors.New("transcript window continuation has no positioned boundary item")
}

// transcriptWindowLastBoundaryCandidate returns the newest positioned
// candidate across the served turns. A forward continuation resumes after the
// last served item, so that item is its proof of the boundary it leaves.
func transcriptWindowLastBoundaryCandidate(
	turns []transcriptWindowCandidateTurn,
	start int,
	end int,
) (appitempaging.TranscriptItemCandidate, error) {
	for index := end - 1; index >= start; index-- {
		if len(turns[index].candidates) > 0 {
			return turns[index].candidates[len(turns[index].candidates)-1], nil
		}
	}
	return appitempaging.TranscriptItemCandidate{}, errors.New("transcript window continuation has no positioned served item")
}

func setTranscriptWindowContinuationProof(
	continuation *transcriptWindowContinuation,
	turns []transcriptWindowCandidateTurn,
	direction transcriptWindowContinuationDirection,
	servedStart int,
	servedEnd int,
	resumeStart int,
	resumeEnd int,
	upstreamWithheld bool,
) error {
	// A continuously positioned boundary anchors on the item the continuation
	// resumes at. A backward whole-turn continuation resumes behind the served
	// page, so its boundary is the oldest served item, the edge the resumed
	// range abuts.
	boundaryStart, boundaryEnd := resumeStart, resumeEnd
	if direction == transcriptWindowContinuationBackward {
		boundaryStart, boundaryEnd = servedStart, servedEnd
	}
	if transcriptWindowHasPositionedCandidates(turns, resumeStart, resumeEnd) {
		boundary, err := transcriptWindowBoundaryCandidate(turns, boundaryStart, boundaryEnd)
		if err != nil {
			boundary, err = transcriptWindowBoundaryCandidate(turns, resumeStart, resumeEnd)
		}
		if err != nil {
			return err
		}
		setTranscriptWindowAnchor(continuation, boundary)
		return nil
	}

	// The resumed range has no positioned item to fence. A digest can prove only
	// a range this page already knows: when the source transfer left turns
	// unread, the resume window reaches past anything the digest covers, so the
	// served edge proves the boundary instead.
	if upstreamWithheld {
		boundary, err := transcriptWindowServedEdgeCandidate(turns, direction, servedStart, servedEnd)
		if err != nil {
			return err
		}
		setTranscriptWindowAnchor(continuation, boundary)
		return nil
	}

	// The entire resumed range is known and empty: its digest covers every shell
	// the continuation will replay, so a changed shell or a newly positioned
	// item inside one is refused rather than replayed as if nothing moved.
	remaining := transcriptItemCandidateResult{}
	for _, turn := range turns[resumeStart:resumeEnd] {
		remaining.TurnIDs = append(remaining.TurnIDs, turn.turn.ID)
		remaining.TurnShells = append(remaining.TurnShells, turn.turn)
	}
	digest, err := emptyTranscriptWindowDigest(remaining)
	if err != nil {
		return err
	}
	continuation.EmptyRangeDigest = digest
	return nil
}

func setTranscriptWindowAnchor(continuation *transcriptWindowContinuation, boundary appitempaging.TranscriptItemCandidate) {
	continuation.AnchorTurnID = boundary.TurnID
	continuation.Position = boundary.Position
	continuation.Version = boundary.Item.Version
}

// transcriptWindowServedEdgeCandidate returns the positioned item at the served
// page's edge: its oldest item for a backward continuation and its newest for a
// forward one.
func transcriptWindowServedEdgeCandidate(
	turns []transcriptWindowCandidateTurn,
	direction transcriptWindowContinuationDirection,
	start int,
	end int,
) (appitempaging.TranscriptItemCandidate, error) {
	if direction == transcriptWindowContinuationBackward {
		return transcriptWindowBoundaryCandidate(turns, start, end)
	}
	return transcriptWindowLastBoundaryCandidate(turns, start, end)
}

func transcriptWindowHasPositionedCandidates(turns []transcriptWindowCandidateTurn, start int, end int) bool {
	for index := start; index < end; index++ {
		if len(turns[index].candidates) > 0 {
			return true
		}
	}
	return false
}

type transcriptWindowSelectedItem struct {
	candidate      appitempaging.TranscriptItemCandidate
	item           appwire.ThreadItem
	bodyBytes      int
	boundTruncated bool
}

type transcriptWindowPreparedTurn struct {
	turn             appwire.Turn
	selected         []transcriptWindowSelectedItem
	excluded         map[string]int
	capWithheld      int
	firstCapWithheld *appitempaging.TranscriptItemCandidate
}

// transcriptItemCandidateResult is the private boundary between a source's
// positioned item projection and the public AppWire response. None of these
// fields are serialized into the response.
type transcriptItemCandidateResult struct {
	Candidates appitempaging.TranscriptItemWindow
	TurnIDs    []string
	TurnShells []appwire.Turn
	Identity   appitempaging.CursorIdentity
	Exhausted  bool
	// WithheldTurns is how many turns the source's bounded transfer did not
	// deliver, beyond Candidates. FirstWithheldTurnID and LastWithheldTurnID
	// name its chronological edges when the source named them.
	WithheldTurns       int
	FirstWithheldTurnID string
	LastWithheldTurnID  string
	History             appsource.HistoryIdentity
}

func transcriptItemCandidateResultFromSource(result appsource.ItemCandidateResult) transcriptItemCandidateResult {
	return transcriptItemCandidateResult{
		Candidates:          result.Candidates,
		Identity:            result.Identity,
		Exhausted:           result.Exhausted,
		WithheldTurns:       result.WithheldTurns,
		FirstWithheldTurnID: result.FirstWithheldTurnID,
		LastWithheldTurnID:  result.LastWithheldTurnID,
		History:             result.History,
	}
}

func itemCandidateResultFromReadResponse(response appwire.ThreadReadResponse) (transcriptItemCandidateResult, error) {
	return itemCandidateResultFromTurns(response.Thread.Turns, response.OlderCursor)
}

func itemCandidateResultFromTurns(turns []appwire.Turn, olderCursor string) (transcriptItemCandidateResult, error) {
	candidates, err := appitempaging.CandidatesFromTurns(turns)
	if err != nil {
		return transcriptItemCandidateResult{}, err
	}
	return transcriptItemCandidateResult{
		Candidates: appitempaging.TranscriptItemWindow{
			Candidates:  candidates,
			OlderCursor: olderCursor,
		},
		TurnIDs:    turnIDsFromTurns(turns),
		TurnShells: cloneTranscriptTurnShells(turns),
		Exhausted:  olderCursor == "",
	}, nil
}

func cloneTranscriptTurnShells(turns []appwire.Turn) []appwire.Turn {
	return appwire.CloneTurns(turns)
}

func turnIDsFromTurns(turns []appwire.Turn) []string {
	seen := make(map[string]bool, len(turns))
	turnIDs := make([]string, 0, len(turns))
	for _, turn := range turns {
		if turn.ID == "" || seen[turn.ID] {
			continue
		}
		seen[turn.ID] = true
		turnIDs = append(turnIDs, turn.ID)
	}
	return turnIDs
}

func sourceItemCandidateResultForRead(ctx context.Context, source appsource.Source, params appwire.ThreadReadParams, response appwire.ThreadReadResponse) (transcriptItemCandidateResult, error) {
	var result transcriptItemCandidateResult
	if itemSource, ok := source.(appsource.ItemReadCandidateSource); ok {
		sourceResult, err := itemSource.ItemCandidatesFromRead(ctx, params, response)
		if err != nil {
			return transcriptItemCandidateResult{}, err
		}
		result = transcriptItemCandidateResultFromSource(sourceResult)
		result.TurnIDs = turnIDsFromTurns(response.Thread.Turns)
		result.TurnShells = cloneTranscriptTurnShells(response.Thread.Turns)
	} else {
		var err error
		result, err = itemCandidateResultFromReadResponse(response)
		if err != nil {
			return transcriptItemCandidateResult{}, err
		}
	}
	if params.TurnWindow == nil {
		return result, nil
	}
	return appendReadOverlayCandidates(result, response)
}

// appendReadOverlayCandidates gives the existing window packer the selected
// live overlay beside the settled source snapshot. A running tool's overlay
// names the recorded call item it supersedes, so it replaces that candidate
// rather than joining it: the packer would otherwise count one call twice
// against the item limit and could serve the settled item while withholding
// its live output. Overlay items have no history position or version, so a
// merged item keeps the recorded position and an appended one gets an
// ephemeral position after the selected settled window; either can be
// displayed and bounded but never acquires a fetch cursor.
func appendReadOverlayCandidates(result transcriptItemCandidateResult, response appwire.ThreadReadResponse) (transcriptItemCandidateResult, error) {
	if len(response.Overlay) == 0 {
		return result, nil
	}
	turns := make(map[string]appwire.Turn, len(response.Thread.Turns))
	for _, turn := range response.Thread.Turns {
		turns[turn.ID] = turn
	}
	candidates := append([]appitempaging.TranscriptItemCandidate(nil), result.Candidates.Candidates...)
	position := appwire.ThreadItemPosition{Item: appwire.NoticeAnchorItem}
	if len(candidates) > 0 {
		last := candidates[len(candidates)-1].Position
		position.Entry = last.Entry
		if last.Item >= appwire.NoticeAnchorItem {
			position.Item = last.Item
			position.Sub = last.Sub
		}
	}
	for _, overlay := range response.Overlay {
		turnID := overlay.TurnID
		if turnID == "" {
			turnID = overlay.Item.TurnID
		}
		if overlay.Kind == appwire.OverlayTool && overlay.HistoryKey != "" {
			if merged := mergeOverlayToolCandidate(candidates, overlay); merged {
				continue
			}
		}
		turn, selected := turns[turnID]
		if !selected {
			continue
		}
		position.Sub++
		item := appwire.CloneThreadItem(overlay.Item)
		item.TurnID = turnID
		if item.TranscriptKey == "" {
			item.TranscriptKey = overlay.Key
		}
		item.Position = new(appwire.ThreadItemPosition)
		*item.Position = position
		item.Version = 0
		item.FetchCursor = ""
		candidates = append(candidates, appitempaging.TranscriptItemCandidate{
			TurnID: turnID, Turn: turn, Item: item, Position: position, HasEarlierItems: true,
		})
	}
	if err := appitempaging.ValidateCandidates(candidates); err != nil {
		return transcriptItemCandidateResult{}, err
	}
	result.Candidates.Candidates = candidates
	return result, nil
}

// mergeOverlayToolCandidate replaces the recorded candidate a running tool's
// overlay supersedes. The live item cannot be fetched: its bytes are not
// retained, so the merged candidate carries no version and no cursor while
// keeping the recorded position and turn.
func mergeOverlayToolCandidate(candidates []appitempaging.TranscriptItemCandidate, overlay appwire.OverlayItem) bool {
	for index := range candidates {
		if candidates[index].Item.TranscriptKey != overlay.HistoryKey {
			continue
		}
		merged := appwire.CloneThreadItem(overlay.Item)
		merged.TurnID = candidates[index].TurnID
		merged.TranscriptKey = candidates[index].Item.TranscriptKey
		position := candidates[index].Position
		merged.Position = &position
		merged.Version = 0
		merged.FetchCursor = ""
		candidates[index].Item = merged
		return true
	}
	return false
}

func sourceItemCandidateResultForList(ctx context.Context, source appsource.Source, params appwire.ThreadTurnsListParams, response appwire.ThreadTurnsListResponse) (transcriptItemCandidateResult, error) {
	if itemSource, ok := source.(appsource.ItemCandidateSource); ok {
		result, err := itemSource.ListItemCandidates(ctx, params)
		if err != nil {
			return transcriptItemCandidateResult{}, err
		}
		converted := transcriptItemCandidateResultFromSource(result)
		converted.TurnIDs = turnIDsFromTurns(response.Data)
		converted.TurnShells = cloneTranscriptTurnShells(response.Data)
		return converted, nil
	}
	result, err := itemCandidateResultFromTurns(response.Data, response.NextCursor)
	result.History = appsource.PageHistoryIdentity(response)
	return result, err
}

func threadWithPackedTurns(base appwire.Thread, turns []appwire.Turn) appwire.Thread {
	base.Turns = turns
	return base
}

func canonicalizeTranscriptItemCandidates(
	source appsource.Source,
	base appwire.Thread,
	candidates []appitempaging.TranscriptItemCandidate,
) ([]appitempaging.TranscriptItemCandidate, error) {
	return canonicalizeTranscriptItemCandidatesWith(base, candidates, func(thread appwire.Thread) appwire.Thread {
		return enrichSourcedThreadImages(source, thread)
	})
}

func canonicalizeTranscriptItemCandidatesWith(
	base appwire.Thread,
	candidates []appitempaging.TranscriptItemCandidate,
	canonicalize func(appwire.Thread) appwire.Thread,
) ([]appitempaging.TranscriptItemCandidate, error) {
	turns, err := appitempaging.RegroupTurnFragments(candidates)
	if err != nil {
		return nil, err
	}
	canonical := canonicalize(threadWithPackedTurns(base, turns))
	items := make(map[appwire.ThreadItemPosition]appwire.ThreadItem, len(candidates))
	shells := make(map[string]appwire.Turn, len(canonical.Turns))
	for _, turn := range canonical.Turns {
		shell := turn
		shell.Items = nil
		shells[turn.ID] = shell
		for _, item := range turn.Items {
			if item.Position != nil {
				items[*item.Position] = item
			}
		}
	}
	result := append([]appitempaging.TranscriptItemCandidate(nil), candidates...)
	for index := range result {
		item, ok := items[result[index].Position]
		if !ok {
			return nil, fmt.Errorf("canonical transcript item missing at position %+v", result[index].Position)
		}
		result[index].Item = item
		// Turn-level stamps the canonicalize pass added (cost estimates and
		// the like) ride the candidate's shell, so the packer's regroup
		// reproduces them instead of the source's unstamped copy.
		if shell, ok := shells[result[index].TurnID]; ok {
			result[index].Turn = shell
		}
	}
	return result, nil
}

func packThreadReadItemCandidates(
	candidates transcriptItemCandidateResult,
	enrich func(appwire.ThreadReadResponse) (appwire.ThreadReadResponse, error),
	requestedLimit ...int,
) (appwire.ThreadReadResponse, error) {
	options := packItemCandidatesOptions{}
	if len(requestedLimit) > 0 {
		options.requestedLimit = requestedLimit[0]
	}
	return packThreadReadItemCandidatesWithOptions(candidates, enrich, options)
}

func packThreadReadWindowItemCandidates(
	candidates transcriptItemCandidateResult,
	enrich func(appwire.ThreadReadResponse) (appwire.ThreadReadResponse, error),
	window transcriptWindowPackOptions,
) (appwire.ThreadReadResponse, error) {
	return packThreadReadItemCandidatesWithOptions(candidates, enrich, packItemCandidatesOptions{window: &window})
}

func packThreadReadItemCandidatesWithOptions(
	candidates transcriptItemCandidateResult,
	enrich func(appwire.ThreadReadResponse) (appwire.ThreadReadResponse, error),
	options packItemCandidatesOptions,
) (appwire.ThreadReadResponse, error) {
	response, err := packItemCandidates(candidates, enrich, func(turns []appwire.Turn, olderCursor string) appwire.ThreadReadResponse {
		return appwire.ThreadReadResponse{
			Thread:      appwire.Thread{Turns: turns},
			OlderCursor: olderCursor,
		}
	}, func(response appwire.ThreadReadResponse) []appwire.Turn { return response.Thread.Turns }, func(response appwire.ThreadReadResponse) appwire.ThreadTurnsListResponse {
		return appwire.ThreadTurnsListResponse{
			Data: response.Thread.Turns, NextCursor: response.OlderCursor, Window: response.Window,
			BootGeneration: response.BootGeneration, Epoch: response.Epoch, Snapshot: response.Snapshot,
			Authoritative: response.Authoritative,
		}
	}, func(response appwire.ThreadReadResponse, window *appwire.ThreadWindowResult) appwire.ThreadReadResponse {
		response.Window = window
		return response
	}, options)
	if err != nil {
		return appwire.ThreadReadResponse{}, err
	}
	if err := appwire.ValidateThreadReadItemResponse(response); err != nil {
		return appwire.ThreadReadResponse{}, err
	}
	return response, nil
}

func packThreadTurnsItemCandidates(
	candidates transcriptItemCandidateResult,
	enrich func(appwire.ThreadTurnsListResponse) (appwire.ThreadTurnsListResponse, error),
	requestedLimit ...int,
) (appwire.ThreadTurnsListResponse, error) {
	options := packItemCandidatesOptions{}
	if len(requestedLimit) > 0 {
		options.requestedLimit = requestedLimit[0]
	}
	return packThreadTurnsItemCandidatesWithOptions(candidates, enrich, options)
}

func packThreadTurnsWindowItemCandidates(
	candidates transcriptItemCandidateResult,
	enrich func(appwire.ThreadTurnsListResponse) (appwire.ThreadTurnsListResponse, error),
	window transcriptWindowPackOptions,
) (appwire.ThreadTurnsListResponse, error) {
	return packThreadTurnsItemCandidatesWithOptions(candidates, enrich, packItemCandidatesOptions{window: &window})
}

func packThreadTurnsItemCandidatesWithOptions(
	candidates transcriptItemCandidateResult,
	enrich func(appwire.ThreadTurnsListResponse) (appwire.ThreadTurnsListResponse, error),
	options packItemCandidatesOptions,
) (appwire.ThreadTurnsListResponse, error) {
	response, err := packItemCandidates(candidates, enrich, func(turns []appwire.Turn, olderCursor string) appwire.ThreadTurnsListResponse {
		return appwire.ThreadTurnsListResponse{
			Data:       turns,
			NextCursor: olderCursor,
		}
	}, func(response appwire.ThreadTurnsListResponse) []appwire.Turn { return response.Data }, func(response appwire.ThreadTurnsListResponse) appwire.ThreadTurnsListResponse {
		return response
	}, func(response appwire.ThreadTurnsListResponse, window *appwire.ThreadWindowResult) appwire.ThreadTurnsListResponse {
		response.Window = window
		return response
	}, options)
	if err != nil {
		return appwire.ThreadTurnsListResponse{}, err
	}
	if err := appwire.ValidateThreadTurnsListItemResponse(response); err != nil {
		return appwire.ThreadTurnsListResponse{}, err
	}
	return response, nil
}

func packItemCandidates[T any](
	result transcriptItemCandidateResult,
	enrich func(T) (T, error),
	build func([]appwire.Turn, string) T,
	// contentTurns reports the transcript content the packer shrinks by
	// dropping items — the turns the response carries, read post-enrich so the
	// measurement tracks what the page would actually transmit, not the fixed
	// envelope (delegate statuses, task aggregates) a thread/read enrich grafts
	// around them. The soft limit exists to bound what a page costs to
	// transmit and to shrink when too large; an envelope no drop can remove
	// must not drive the decision, or every window of a delegate-heavy session
	// strips to a single item.
	contentTurns func(T) []appwire.Turn,
	// page projects the response into the thread/turns page a consumer of the
	// same bytes receives, so the packer can measure that consumer's complete
	// envelope (its recovery follow-ups included) before serving a page.
	page func(T) appwire.ThreadTurnsListResponse,
	setWindow func(T, *appwire.ThreadWindowResult) T,
	options packItemCandidatesOptions,
) (T, error) {
	var zero T
	var err error
	candidates := append([]appitempaging.TranscriptItemCandidate(nil), result.Candidates.Candidates...)
	if options.window != nil && options.window.CanonicalizeCandidates != nil {
		candidates, err = options.window.CanonicalizeCandidates(candidates)
		if err != nil {
			return zero, fmt.Errorf("canonicalize transcript item candidates: %w", err)
		}
	} else if options.canonicalizeCandidates != nil {
		candidates, err = options.canonicalizeCandidates(candidates)
		if err != nil {
			return zero, fmt.Errorf("canonicalize transcript item candidates: %w", err)
		}
	}
	if err := appitempaging.ValidateCandidates(candidates); err != nil {
		return zero, fmt.Errorf("invalid transcript item candidates: %w", err)
	}
	if err := validateSourceItemContinuation(result, candidates); err != nil {
		return zero, err
	}

	if options.window != nil {
		windowOptions := *options.window
		if err := appwire.ValidateThreadWindowParams(windowOptions.Params, windowOptions.ItemLimit); err != nil {
			return zero, err
		}
		if windowOptions.Params.TurnWindow == nil {
			return zero, appwire.InvalidParams("window packing requires turnWindow")
		}
		itemLimit := windowOptions.ItemLimit
		if itemLimit == 0 {
			itemLimit = transcriptWindowDefaultItemLimit
		}
		previewBytes := windowOptions.Params.PreviewBytes
		if previewBytes == 0 {
			previewBytes = transcriptWindowDefaultPreviewBytes
		}
		messageBytes := windowOptions.Params.MessageBytes
		if messageBytes == 0 {
			messageBytes = transcriptWindowDefaultMessageBytes
		}
		effectiveBudget := windowOptions.Params.WindowBudgetBytes
		if effectiveBudget == 0 {
			effectiveBudget = transcriptWindowDefaultBudgetBytes
		}
		if effectiveBudget < transcriptWindowBudgetFloorBytes {
			effectiveBudget = transcriptWindowBudgetFloorBytes
		}
		if effectiveBudget > transcriptWindowMaximumContentBudget {
			effectiveBudget = transcriptWindowMaximumContentBudget
		}

		candidateTurns := transcriptWindowCandidateTurns(result, candidates)

		prepared := make([]transcriptWindowPreparedTurn, 0, len(candidateTurns))
		for _, candidateTurn := range candidateTurns {
			preparedTurn := transcriptWindowPreparedTurn{turn: candidateTurn.turn}
			var selectedCandidates []appitempaging.TranscriptItemCandidate
			for _, candidate := range candidateTurn.candidates {
				if !transcriptWindowIncludesItem(windowOptions.Params.ItemTypes, candidate.Item) {
					if preparedTurn.excluded == nil {
						preparedTurn.excluded = make(map[string]int)
					}
					preparedTurn.excluded[candidate.Item.Type]++
					continue
				}
				selectedCandidates = append(selectedCandidates, candidate)
			}
			if len(selectedCandidates) > itemLimit {
				preparedTurn.capWithheld = len(selectedCandidates) - itemLimit
				// An in-flight item has no version, so it cannot fence a
				// continuation: resuming at a later item would skip it. A
				// withheld suffix that starts with one is recovered by
				// rereading the turn after it settles.
				if first := selectedCandidates[itemLimit]; first.Item.Version != 0 {
					preparedTurn.firstCapWithheld = &first
				}
				selectedCandidates = selectedCandidates[:itemLimit]
			}
			for _, candidate := range selectedCandidates {
				if windowOptions.RetainCanonicalItem != nil {
					candidate, err = windowOptions.RetainCanonicalItem(candidate)
					if err != nil {
						return zero, fmt.Errorf("retain transcript item canonical bytes: %w", err)
					}
				}
				item, bodyBytes, truncated := transcriptWindowBoundItem(candidate.Item, previewBytes, messageBytes)
				preparedTurn.selected = append(preparedTurn.selected, transcriptWindowSelectedItem{
					candidate: candidate, item: item, bodyBytes: bodyBytes, boundTruncated: truncated,
				})
			}
			prepared = append(prepared, preparedTurn)
		}

		windowResult := &appwire.ThreadWindowResult{EffectiveBudgetBytes: effectiveBudget, AppliedBy: windowOptions.AppliedBy}
		if len(prepared) == 0 {
			response := setWindow(build([]appwire.Turn{}, ""), windowResult)
			if enrich != nil {
				response, err = enrich(response)
				if err != nil {
					return zero, err
				}
			}
			if sizeErr := packedResultSize(response); sizeErr != nil {
				return zero, sizeErr
			}
			return response, nil
		}

		direction := transcriptWindowContinuationBackward
		trimmedEnd := "oldest"
		if windowOptions.Params.TurnWindow != nil && windowOptions.Params.TurnWindow.Since != "" {
			direction = transcriptWindowContinuationForward
			trimmedEnd = "newest"
		}
		sourceWithheldTurns := result.WithheldTurns
		if sourceWithheldTurns == 0 && !result.Exhausted && windowOptions.Params.TurnWindow != nil && windowOptions.Params.TurnWindow.Latest > len(prepared) {
			sourceWithheldTurns = windowOptions.Params.TurnWindow.Latest - len(prepared)
		}
		// One cache per measurement space: the pump measures built turns before
		// enrichment, and the content checks measure the enriched page. The
		// stripped retry builds a third byte shape (its items omit their call
		// lists), so it gets its own cache as well.
		windowTurnSizes, windowContentSizes, strippedContentSizes := windowOptions.turnSizes, windowOptions.contentSizes, windowOptions.strippedContentSizes
		start, end := 0, len(prepared)
		for {
			cursorLines := 0
			turns := make([]appwire.Turn, 0, end-start)
			for turnIndex := start; turnIndex < end; turnIndex++ {
				preparedTurn := prepared[turnIndex]
				turn := preparedTurn.turn
				turn.Items = nil
				turn.ItemsView = appwire.TurnItemsViewFragment
				turn.Elision = nil
				elision := &appwire.ThreadTurnElision{}
				if len(preparedTurn.excluded) > 0 {
					elision.ExcludedByType = preparedTurn.excluded
					elision.TypeExcludedRecovery = appwire.ThreadElisionRecoveryWiderItemTypes
				}
				elision.CapWithheld = preparedTurn.capWithheld
				var firstContinuation *appitempaging.TranscriptItemCandidate
				if preparedTurn.firstCapWithheld != nil {
					first := *preparedTurn.firstCapWithheld
					firstContinuation = &first
				}
				boundTruncated := make([]bool, 0, len(preparedTurn.selected))
				bodyBytes := make([]int, 0, len(preparedTurn.selected))
				lineCandidates := make([]appitempaging.TranscriptItemCandidate, 0, len(preparedTurn.selected))
				for _, selectedItem := range preparedTurn.selected {
					item := selectedItem.item
					if selectedItem.boundTruncated {
						item.Truncated = true
						item.TruncatedBytes = selectedItem.bodyBytes
						if item.Version == 0 {
							item.InFlight = true
						} else if cursorLines < transcriptWindowCursorLineLimit {
							cursor, cursorErr := mintTranscriptWindowFetchCursor(windowOptions, selectedItem.candidate)
							if cursorErr != nil {
								return zero, cursorErr
							}
							item.FetchCursor = cursor
							cursorLines++
						} else {
							elision.TruncatedBeyondCursorLimit++
							elision.TruncatedBeyondCursorLimitRecovery = appwire.ThreadElisionRecoveryWiderByteBound
						}
					}
					turn.Items = append(turn.Items, item)
					boundTruncated = append(boundTruncated, selectedItem.boundTruncated)
					bodyBytes = append(bodyBytes, selectedItem.bodyBytes)
					lineCandidates = append(lineCandidates, selectedItem.candidate)
				}

				continuationKey := appwire.ThreadItemPosition{}
				continuationSet := false
				setContinuation := func() error {
					if firstContinuation == nil {
						elision.ContinuationCursor = ""
						continuationSet = false
						return nil
					}
					if continuationSet && continuationKey == firstContinuation.Position {
						return nil
					}
					cursor, cursorErr := mintTranscriptWindowContinuation(windowOptions, transcriptWindowContinuation{
						Direction:    transcriptWindowContinuationForward,
						TurnID:       preparedTurn.turn.ID,
						AnchorTurnID: firstContinuation.TurnID,
						Position:     firstContinuation.Position,
						Version:      firstContinuation.Item.Version,
						ResumeWindow: &appwire.ThreadTurnWindow{Turn: preparedTurn.turn.ID},
					})
					if cursorErr != nil {
						return cursorErr
					}
					elision.ContinuationCursor = cursor
					continuationKey = firstContinuation.Position
					continuationSet = true
					return nil
				}
				if err := setContinuation(); err != nil {
					return zero, err
				}
				if preparedTurn.capWithheld > 0 {
					elision.CapWithheldRecovery = appwire.ThreadElisionRecoveryRereadSettled
					if elision.ContinuationCursor != "" {
						elision.CapWithheldRecovery = appwire.ThreadElisionRecoveryContinuation
					}
				}
				attachTranscriptWindowElision(&turn, elision)

				for {
					turnSize, sizeErr := transcriptWindowTurnEncodedSize(windowTurnSizes, turn)
					if sizeErr != nil {
						return zero, sizeErr
					}
					if turnSize <= effectiveBudget {
						break
					}
					// A stamp passes the per-item bound and still pushes the turn
					// over its budget. Body trimming cannot shrink it, so a body
					// elided while the stamp is present is charged for metadata
					// the reader never asked for - and the reply text is what
					// pays. Adopt the stamp-free turn whenever one exists, not
					// only when it alone fits: the body loop must measure what
					// the reader would actually receive.
					if omitted, changed := transcriptWindowTurnOmitStamps(turn); changed {
						turn = omitted
						omittedSize, omittedErr := transcriptWindowTurnEncodedSize(windowTurnSizes, turn)
						if omittedErr != nil {
							return zero, omittedErr
						}
						if omittedSize <= effectiveBudget {
							break
						}
					}
					itemIndex := -1
					for i := range turn.Items {
						if !transcriptWindowItemHasBody(turn.Items[i]) {
							continue
						}
						prefix := turn
						prefix.Items = turn.Items[:i+1]
						prefixSize, prefixErr := transcriptWindowTurnEncodedSize(windowTurnSizes, prefix)
						if prefixErr != nil {
							return zero, prefixErr
						}
						if prefixSize > effectiveBudget {
							itemIndex = i
							break
						}
					}
					if itemIndex < 0 {
						for i, v := range slices.Backward(turn.Items) {
							if transcriptWindowItemHasBody(v) {
								itemIndex = i
								break
							}
						}
					}
					if itemIndex < 0 {
						break
					}
					item := transcriptWindowBodylessItem(turn.Items[itemIndex], bodyBytes[itemIndex])
					if boundTruncated[itemIndex] {
						turn.Items[itemIndex] = item
						continue
					}
					candidate := lineCandidates[itemIndex]
					if item.Version == 0 {
						item.InFlight = true
						turn.Items[itemIndex] = item
					} else if cursorLines < transcriptWindowCursorLineLimit {
						cursor, cursorErr := mintTranscriptWindowFetchCursor(windowOptions, candidate)
						if cursorErr != nil {
							return zero, cursorErr
						}
						item.FetchCursor = cursor
						cursorLines++
						turn.Items[itemIndex] = item
					} else {
						// The continuation cursor resumes at this item, so the
						// rest of the turn belongs to that page: serving a later
						// item here would serve it twice.
						elision.ElidedBeyondCursorLimit += len(turn.Items) - itemIndex
						turn.Items = turn.Items[:itemIndex]
						boundTruncated = boundTruncated[:itemIndex]
						bodyBytes = bodyBytes[:itemIndex]
						lineCandidates = lineCandidates[:itemIndex]
						elision.ElidedBeyondCursorLimitRecovery = appwire.ThreadElisionRecoveryContinuation
						first := candidate
						if firstContinuation == nil || appitempaging.ComparePosition(first.Position, firstContinuation.Position) < 0 {
							firstContinuation = &first
						}
						if err := setContinuation(); err != nil {
							return zero, err
						}
					}
					attachTranscriptWindowElision(&turn, elision)
				}
				turns = append(turns, turn)
			}

			windowResult.ServedTurns = len(turns)
			windowResult.WithheldTurns = len(prepared) - len(turns) + sourceWithheldTurns
			windowResult.FirstServedTurnID = turns[0].ID
			windowResult.LastServedTurnID = turns[len(turns)-1].ID
			windowResult.FirstWithheldTurnID = ""
			windowResult.LastWithheldTurnID = ""
			windowResult.TrimmedEnd = ""
			windowResult.ContinuationCursor = ""
			if windowResult.WithheldTurns > 0 {
				windowResult.TrimmedEnd = trimmedEnd
				request := transcriptWindowContinuation{Direction: direction}
				switch {
				case start > 0:
					// Locally trimmed turns belong between the served page and
					// any turns the upstream transfer still withheld.
					windowResult.FirstWithheldTurnID = result.FirstWithheldTurnID
					if windowResult.FirstWithheldTurnID == "" {
						windowResult.FirstWithheldTurnID = prepared[0].turn.ID
					}
					windowResult.LastWithheldTurnID = prepared[start-1].turn.ID
					request.TurnID = prepared[0].turn.ID
					request.ResumeWindow = &appwire.ThreadTurnWindow{Before: &appwire.ThreadTurnBoundary{
						TurnID: turns[0].ID, Limit: windowResult.WithheldTurns,
					}}
					if proofErr := setTranscriptWindowContinuationProof(&request, candidateTurns, direction, start, end, 0, start, sourceWithheldTurns > 0); proofErr != nil {
						return zero, proofErr
					}
				case end < len(prepared):
					// Locally trimmed turns precede any turns the upstream
					// transfer still withheld.
					windowResult.FirstWithheldTurnID = prepared[end].turn.ID
					windowResult.LastWithheldTurnID = result.LastWithheldTurnID
					if windowResult.LastWithheldTurnID == "" {
						windowResult.LastWithheldTurnID = prepared[len(prepared)-1].turn.ID
					}
					request.TurnID = prepared[end].turn.ID
					request.ResumeWindow = &appwire.ThreadTurnWindow{
						Since: turns[len(turns)-1].ID, Limit: windowResult.WithheldTurns,
					}
					if proofErr := setTranscriptWindowContinuationProof(&request, candidateTurns, direction, start, end, end, len(candidateTurns), sourceWithheldTurns > 0); proofErr != nil {
						return zero, proofErr
					}
				default:
					// The transfer withheld turns beyond everything it delivered,
					// so the served page is one edge of the source window. Resume
					// past the served edge and name the withheld turns the source
					// reported.
					windowResult.FirstWithheldTurnID = result.FirstWithheldTurnID
					windowResult.LastWithheldTurnID = result.LastWithheldTurnID
					request.TurnID = result.FirstWithheldTurnID
					if request.TurnID == "" {
						request.TurnID = prepared[0].turn.ID
					}
					if direction == transcriptWindowContinuationForward {
						request.ResumeWindow = &appwire.ThreadTurnWindow{
							Since: turns[len(turns)-1].ID, Limit: windowResult.WithheldTurns,
						}
						boundary, boundaryErr := transcriptWindowLastBoundaryCandidate(candidateTurns, start, end)
						if boundaryErr != nil {
							return zero, boundaryErr
						}
						request.AnchorTurnID = boundary.TurnID
						request.Position = boundary.Position
						request.Version = boundary.Item.Version
					} else {
						request.ResumeWindow = &appwire.ThreadTurnWindow{Before: &appwire.ThreadTurnBoundary{
							TurnID: turns[0].ID, Limit: windowResult.WithheldTurns,
						}}
						boundary, boundaryErr := transcriptWindowBoundaryCandidate(candidateTurns, start, end)
						if boundaryErr != nil {
							return zero, boundaryErr
						}
						request.AnchorTurnID = boundary.TurnID
						request.Position = boundary.Position
						request.Version = boundary.Item.Version
					}
				}
				cursor, cursorErr := mintTranscriptWindowContinuation(windowOptions, request)
				if cursorErr != nil {
					return zero, cursorErr
				}
				windowResult.ContinuationCursor = cursor
			}

			response := setWindow(build(turns, ""), windowResult)
			if enrich != nil {
				response, err = enrich(response)
				if err != nil {
					return zero, err
				}
			}
			contentBytes, sizeErr := transcriptWindowTurnsContentSize(windowContentSizes, contentTurns(response))
			if sizeErr != nil {
				return zero, sizeErr
			}
			contentFits := contentBytes <= effectiveBudget
			if contentFits && windowOptions.StructuredFollowUpParams != nil {
				structuredBytes, marshalErr := transcriptWindowStructuredPageSize(page(response), *windowOptions.StructuredFollowUpParams)
				if marshalErr != nil {
					return zero, marshalErr
				}
				if structuredBytes > transcriptWindowMaximumContentBudget {
					// Reserve the measured overflow in the content budget and
					// keep trimming against the cheaper content-only measure.
					// A dropped turn also drops its follow-up, so the reduced
					// budget stays an upper bound on the structured page and
					// no iteration returns an over-cap response.
					contentFits = false
					effectiveBudget = max(contentBytes-(structuredBytes-transcriptWindowMaximumContentBudget), 0)
				}
			}
			if contentFits || end-start == 1 {
				return response, nil
			}
			// The combined page overruns while each turn fits alone: optional
			// call lists are the difference between serving every message and
			// sending the reader to a continuation for a turn whose bodies
			// already fit. Try the cheaper omission before withholding a turn.
			if stripped, changed := transcriptWindowTurnsOmitStamps(turns); changed {
				stripped := setWindow(build(stripped, ""), windowResult)
				if enrich != nil {
					stripped, err = enrich(stripped)
					if err != nil {
						return zero, err
					}
				}
				strippedBytes, sizeErr := transcriptWindowTurnsContentSize(strippedContentSizes, contentTurns(stripped))
				if sizeErr != nil {
					return zero, sizeErr
				}
				if strippedBytes <= effectiveBudget {
					// The content measure does not see per-turn recovery
					// follow-ups. Without this the stripped page returns here
					// and the final Manager cap rejects it whole, so the reader
					// gets no turns and no continuation. The budget above is a
					// content measure; the page has to survive the response cap
					// it is finally checked against, follow-ups included.
					//
					// Compare against the same limit the unstripped page above
					// is held to, not the bare response cap: the final
					// response adds envelope fields after packing, and the
					// original check reserves that margin. Measuring the
					// stripped page against the bare cap would accept a page
					// whose follow-ups and envelope land in the margin band,
					// and the final fitter would then refuse the whole page
					// with the call lists already gone.
					structuredFits := true
					if windowOptions.StructuredFollowUpParams != nil {
						structuredBytes, structuredErr := transcriptWindowStructuredPageSize(page(stripped), *windowOptions.StructuredFollowUpParams)
						if structuredErr != nil {
							return zero, structuredErr
						}
						structuredFits = structuredBytes <= transcriptWindowMaximumContentBudget
					}
					if structuredFits {
						return stripped, nil
					}
				}
			}
			if direction == transcriptWindowContinuationForward {
				end--
				for end > start+1 && len(candidateTurns[end].candidates) == 0 {
					end--
				}
			} else {
				start++
			}
		}
	}

	itemLimit := appwire.TranscriptItemPageLimit
	if options.requestedLimit != 0 {
		itemLimit = options.requestedLimit
	}
	itemLimit, err = appwire.NormalizeTranscriptItemLimitForView(itemLimit, options.itemsView)
	if err != nil {
		return zero, err
	}
	selected, hasOlder, err := appitempaging.SelectCandidatesForView(candidates, nil, itemLimit, options.itemsView)
	if err != nil {
		return zero, fmt.Errorf("select transcript item candidates: %w", err)
	}
	// A source may have already selected its bounded window. In that case the
	// candidate slice itself has no omitted prefix, but Exhausted=false (and the
	// source cursor) still says that older positions remain outside the window.
	hasOlder = hasOlder || !result.Exhausted
	if len(selected) == 0 {
		if hasOlder {
			return zero, errors.New("transcript item source reports older candidates without a page")
		}
		response := build([]appwire.Turn{}, "")
		if enrich != nil {
			response, err = enrich(response)
			if err != nil {
				return zero, err
			}
		}
		if sizeErr := packedResultSize(response); sizeErr != nil {
			return zero, sizeErr
		}
		return response, nil
	}

	// SelectCandidates returns the newest candidates in chronological order.
	// Remove only the oldest selected item when enrichment makes the typed
	// result too large. The nearest item is always retained, even if it alone
	// exceeds the soft target.
	selectedStart := len(candidates) - len(selected)
	// The probe stamp bound depends only on the item and the fit's one read
	// limit, so bound each item once instead of re-marshaling its call list for
	// every probed window. Probes start at selectedStart or later, so entries
	// before it are never read.
	probeItems := make([]appwire.ThreadItem, len(candidates))
	for i := selectedStart; i < len(candidates); i++ {
		probeItems[i] = boundTranscriptItemStamp(candidates[i].Item, transcriptReadStampLimitBytes)
	}
	turnSizes := &transcriptTurnSizeCache{}
	// buildPage builds one candidate window. stampLimit bounds the per-call
	// resolution stamps alone: a page carries every selected item, so several
	// sub-limit call lists can add up past the soft limit, and costing the
	// reader an item for metadata it does not need is worse than serving the
	// page without the lists.
	buildPage := func(start, stampLimit int, measure bool) (T, int, bool, error) {
		page := append([]appitempaging.TranscriptItemCandidate(nil), candidates[start:]...)
		for i := range page {
			if stampLimit == transcriptReadStampLimitBytes {
				page[i].Item = probeItems[start+i]
			} else {
				page[i].Item = boundTranscriptItemStamp(page[i].Item, stampLimit)
			}
		}
		// Whether THIS built page kept any call list. The caller's candidates
		// are not the answer: the per-item bound may already have removed a
		// long list, in which case a stripped rebuild changes nothing.
		retainedLists := pageCarriesCallLists(page)
		older := hasOlder || selectedStart > 0
		olderCursor, cursorErr := packedOlderCursor(result, page[0].Position, older)
		if cursorErr != nil {
			return zero, 0, false, cursorErr
		}
		page = appitempaging.NormalizeProjectedItemCompleteness(page)
		turns, regroupErr := appitempaging.RegroupTurnFragments(page)
		if regroupErr != nil {
			return zero, 0, false, fmt.Errorf("regroup transcript item fragments: %w", regroupErr)
		}
		response := build(turns, olderCursor)
		if enrich != nil {
			var enrichErr error
			response, enrichErr = enrich(response)
			if enrichErr != nil {
				return zero, 0, false, enrichErr
			}
		}
		if !measure {
			return response, 0, retainedLists, nil
		}
		size, marshalErr := transcriptItemTurnsSize(turnSizes, contentTurns(response), false)
		if marshalErr != nil {
			return zero, 0, false, fmt.Errorf("marshal transcript item turns: %w", marshalErr)
		}
		return response, size, retainedLists, nil
	}
	// Each probe builds one candidate suffix. The candidate slice was
	// canonicalized once above, so a probe never rereads a mutable image file.
	// Stripped sizes are measured in memory from the already-built turns: the
	// only thing the stripped retry changes is optional call lists.
	type packProbe struct {
		response      T
		size          int
		retainedLists bool
		// strippedSize is -1 when the page kept no call list to omit.
		strippedSize int
	}
	probe := func(start int) (packProbe, error) {
		selectedStart = start
		response, size, retainedLists, buildErr := buildPage(start, transcriptReadStampLimitBytes, true)
		if buildErr != nil {
			return packProbe{}, buildErr
		}
		result := packProbe{response: response, size: size, retainedLists: retainedLists, strippedSize: -1}
		if retainedLists {
			strippedTurns, changed := transcriptWindowTurnsOmitStamps(contentTurns(response))
			if changed {
				strippedSize, marshalErr := transcriptItemTurnsSize(turnSizes, strippedTurns, true)
				if marshalErr != nil {
					return packProbe{}, fmt.Errorf("marshal transcript item turns: %w", marshalErr)
				}
				result.strippedSize = strippedSize
			}
		}
		return result, nil
	}
	// accepts reports whether the linear packer would serve this window: the
	// stamped page fits, the stripped page fits, or the window is the single
	// nearest item it always retains (#6323).
	accepts := func(pack packProbe, start int) bool {
		if pack.size <= transcriptRPCResultSoftLimit {
			return true
		}
		if pack.strippedSize >= 0 && pack.strippedSize <= transcriptRPCResultSoftLimit {
			return true
		}
		return start == len(candidates)-1
	}
	buildStripped := func(start int) (T, error) {
		stripped, _, _, buildErr := buildPage(start, 0, false)
		return stripped, buildErr
	}
	serve := func(pack packProbe, start int) (T, error) {
		if pack.size <= transcriptRPCResultSoftLimit {
			return pack.response, nil
		}
		// The nearest item is always retained, even alone over the target. Serve
		// the stripped copy when it exists: it keeps the body, the turn links
		// and the paging cursor while dropping only optional metadata (#6323).
		if pack.strippedSize >= 0 {
			return buildStripped(start)
		}
		return pack.response, nil
	}

	// The newest window is the overwhelmingly common case; test it first so a
	// page that fits pays exactly one build. Sizes only shrink as the suffix
	// start advances (no probe changes another item), so after that the
	// smallest accepting start is a lower-bound search.
	if pack, probeErr := probe(selectedStart); probeErr != nil {
		return zero, probeErr
	} else if accepts(pack, selectedStart) {
		return serve(pack, selectedStart)
	}
	lo, hi := selectedStart+1, len(candidates)-1
	for lo < hi {
		mid := lo + (hi-lo)/2
		pack, probeErr := probe(mid)
		if probeErr != nil {
			return zero, probeErr
		}
		if accepts(pack, mid) {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	final, probeErr := probe(lo)
	if probeErr != nil {
		return zero, probeErr
	}
	return serve(final, lo)
}

func transcriptWindowIncludesItem(itemTypes []string, item appwire.ThreadItem) bool {
	if len(itemTypes) == 0 {
		return true
	}
	for _, itemType := range itemTypes {
		if itemType == item.Type {
			return true
		}
		if itemType == "messages" {
			switch item.Type {
			case "agentMessage", "userMessage":
				return true
			case "steering":
				if item.Source == "user" {
					return true
				}
			}
		}
	}
	return false
}

func transcriptWindowBoundItem(item appwire.ThreadItem, previewBytes, messageBytes int) (appwire.ThreadItem, int, bool) {
	bodyBytes := transcriptWindowItemBodyBytes(item)
	truncated := false
	if (item.Type == "agentMessage" || item.Type == "userMessage") && len(item.Text) > messageBytes {
		item.Text = transcriptWindowUTF8Prefix(item.Text, messageBytes)
		truncated = true
	}
	if item.Output != "" && len(item.Output) > previewBytes {
		item.Output = transcriptWindowUTF8Prefix(item.Output, previewBytes)
		truncated = true
	}
	item = boundTranscriptItemStamp(item, transcriptReadStampLimitBytes)
	return item, bodyBytes, truncated
}

func transcriptWindowUTF8Prefix(value string, limit int) string {
	if limit >= len(value) {
		return value
	}
	if limit <= 0 {
		return ""
	}
	prefix := value[:limit]
	for !utf8.ValidString(prefix) {
		_, size := utf8.DecodeLastRuneInString(prefix)
		if size == 0 {
			return ""
		}
		prefix = prefix[:len(prefix)-size]
	}
	return prefix
}

func transcriptWindowItemBodyBytes(item appwire.ThreadItem) int {
	size := len(item.Text) + len(item.Delta) + len(item.ArgumentsJSON) + len(item.Description) + len(item.Output) + len(item.Error) + len(item.Raw)
	if encoded, err := json.Marshal(item.Images); err == nil && len(item.Images) > 0 {
		size += len(encoded)
	}
	if encoded, err := json.Marshal(item.OutputImages); err == nil && len(item.OutputImages) > 0 {
		size += len(encoded)
	}
	if encoded, err := json.Marshal(item.Files); err == nil && len(item.Files) > 0 {
		size += len(encoded)
	}
	return size
}

// boundTranscriptItemStamp omits an oversized per-call resolution stamp as a
// UNIT on a bounded read, keeping the reply and its turn links (#6323).
//
// The stamp is not a body: body trimming cannot shrink it, so a reply carrying
// thousands of call pairs exceeds the whole Manager read cap no matter which
// item limit the read asks for, and the read is refused with no data at all.
// Dropping the call list returns that reply as an unstamped one, which is the
// pre-stamp matching, so the read loses a recap it could not have attributed
// anyway. answerToTurnIds and resolvedAskLegacyCount stay: both are small, and
// both are still load-bearing.
//
// The observation is copied before editing. Bounding a read must not rewrite
// the canonical item the caller retains, so the full stamp survives in the
// projection every other read serves.
func boundTranscriptItemStamp(item appwire.ThreadItem, limit int) appwire.ThreadItem {
	bounded, _ := appitempaging.OmitResolvedAskCalls(item, limit)
	return bounded
}

func transcriptWindowItemHasBody(item appwire.ThreadItem) bool {
	return item.Text != "" || item.Delta != "" || len(item.Images) > 0 || len(item.Files) > 0 || item.ArgumentsJSON != "" || item.Description != "" || item.Output != "" || item.Error != "" || len(item.OutputImages) > 0 || len(item.Raw) > 0
}

// pageCarriesCallLists reports whether any item in the window still has a
// per-call resolution stamp the bound would remove. A window with none cannot
// shrink by omitting them, so the stripped retry is skipped (#6323).
func pageCarriesCallLists(items []appitempaging.TranscriptItemCandidate) bool {
	for i := range items {
		observation := items[i].Item.Observation
		if observation != nil && len(observation.ResolvedAskCalls) > 0 {
			return true
		}
	}
	return false
}

// transcriptWindowTurnOmitStamps returns the turn with every per-call
// resolution stamp omitted, reporting whether anything changed (#6323).
//
// The turn keeps its items, their bodies, its elision record and its links: a
// budget overflow caused by optional metadata must not cost the reader the
// reply text. The items are copied, so the caller's canonical items keep the
// full stamps.
func transcriptWindowTurnOmitStamps(turn appwire.Turn) (appwire.Turn, bool) {
	changed := false
	var items []appwire.ThreadItem
	for i := range turn.Items {
		omitted := boundTranscriptItemStamp(turn.Items[i], 0)
		if turn.Items[i].Observation == nil || omitted.Observation == nil ||
			len(omitted.Observation.ResolvedAskCalls) == len(turn.Items[i].Observation.ResolvedAskCalls) {
			continue
		}
		if !changed {
			// A trimming attempt that removes nothing must not copy, and the
			// page is retried at every window size. Copy on the first change
			// so the caller's canonical items keep their full stamps.
			changed = true
			items = make([]appwire.ThreadItem, len(turn.Items))
			copy(items, turn.Items)
		}
		items[i] = omitted
	}
	if !changed {
		return turn, false
	}
	turn.Items = items
	return turn, true
}

// transcriptWindowTurnsOmitStamps applies transcriptWindowTurnOmitStamps across
// a page, reporting whether any turn carried a call list (#6323).
func transcriptWindowTurnsOmitStamps(turns []appwire.Turn) ([]appwire.Turn, bool) {
	changed := false
	var pageTurns []appwire.Turn
	for i := range turns {
		omitted, turnChanged := transcriptWindowTurnOmitStamps(turns[i])
		if !turnChanged {
			continue
		}
		if !changed {
			changed = true
			pageTurns = make([]appwire.Turn, len(turns))
			copy(pageTurns, turns)
		}
		pageTurns[i] = omitted
	}
	if !changed {
		return turns, false
	}
	return pageTurns, true
}

func transcriptWindowBodylessItem(item appwire.ThreadItem, bodyBytes int) appwire.ThreadItem {
	item.Text = ""
	item.Delta = ""
	item.Images = nil
	item.Files = nil
	item.ArgumentsJSON = ""
	item.Description = ""
	item.Output = ""
	item.Error = ""
	item.OutputImages = nil
	item.Raw = nil
	item.Truncated = true
	item.TruncatedBytes = bodyBytes
	return item
}

func mintTranscriptWindowFetchCursor(options transcriptWindowPackOptions, candidate appitempaging.TranscriptItemCandidate) (string, error) {
	if options.MintFetchCursor == nil {
		return "", errors.New("transcript window requires a fetch cursor callback")
	}
	token, err := options.fetchToken(candidate)
	if err != nil {
		return "", err
	}
	cursor, err := options.MintFetchCursor(candidate, token)
	if err != nil {
		return "", fmt.Errorf("mint transcript item fetch cursor: %w", err)
	}
	if cursor == "" {
		return "", errors.New("transcript item fetch cursor callback returned an empty cursor")
	}
	if options.RetainFetchItem != nil {
		if err := options.RetainFetchItem(token, candidate); err != nil {
			return "", fmt.Errorf("retain transcript item fetch bytes: %w", err)
		}
	}
	return cursor, nil
}

// transcriptWindowFetchTokens carries the window identity and the view owner's
// token assignment into the packer's mint callbacks.
type transcriptWindowFetchTokens struct {
	identity appitempaging.CursorIdentity
	assign   func(appitempaging.CursorIdentity, appitempaging.TranscriptItemCandidate) (string, error)
}

func (o transcriptWindowPackOptions) fetchToken(candidate appitempaging.TranscriptItemCandidate) (string, error) {
	if o.fetchTokens == nil {
		return defaultFetchToken(appitempaging.CursorIdentity{}, candidate), nil
	}
	if o.fetchTokens.assign != nil {
		return o.fetchTokens.assign(o.fetchTokens.identity, candidate)
	}
	return defaultFetchToken(o.fetchTokens.identity, candidate), nil
}

// defaultFetchToken is the deterministic token for a packer with no retained
// store. It never revives an evicted entry because such a packer retains none.
func defaultFetchToken(identity appitempaging.CursorIdentity, candidate appitempaging.TranscriptItemCandidate) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%d\x00%d\x00%d", identity.ThreadRef, identity.Incarnation,
		candidate.Position.Entry, candidate.Position.Item, candidate.Item.Version)))
	return hex.EncodeToString(sum[:8]) + "-" + hex.EncodeToString(sum[8:16])
}

func mintTranscriptWindowContinuation(options transcriptWindowPackOptions, request transcriptWindowContinuation) (string, error) {
	if options.MintContinuationCursor == nil {
		return "", errors.New("transcript window requires a continuation cursor callback")
	}
	cursor, err := options.MintContinuationCursor(request)
	if err != nil {
		return "", fmt.Errorf("mint transcript window continuation cursor: %w", err)
	}
	if cursor == "" {
		return "", errors.New("transcript window continuation callback returned an empty cursor")
	}
	return cursor, nil
}

func attachTranscriptWindowElision(turn *appwire.Turn, elision *appwire.ThreadTurnElision) {
	if len(elision.ExcludedByType) == 0 && elision.CapWithheld == 0 && elision.TruncatedBeyondCursorLimit == 0 && elision.ElidedBeyondCursorLimit == 0 {
		turn.Elision = nil
		return
	}
	turn.Elision = elision
}

// transcriptWindowTurnEncodedSize returns len(json.Marshal([]appwire.Turn{turn})).
// A nil cache measures the turn whole, which is the uncached behavior tests
// compare the cached fit against.
func transcriptWindowTurnEncodedSize(cache *transcriptWindowTurnSizeCache, turn appwire.Turn) (int, error) {
	if cache == nil {
		encoded, err := transcriptWindowMarshal([]appwire.Turn{turn})
		if err != nil {
			return 0, fmt.Errorf("marshal transcript window turn: %w", err)
		}
		return len(encoded), nil
	}
	size, err := cache.turnSize(turn)
	if err != nil {
		return 0, fmt.Errorf("marshal transcript window turn: %w", err)
	}
	return size + len("[]"), nil
}

// transcriptWindowTurnsContentSize returns len(json.Marshal(turns)). A nil
// cache measures the page whole, which is the uncached behavior tests compare
// the cached fit against.
func transcriptWindowTurnsContentSize(cache *transcriptWindowTurnSizeCache, turns []appwire.Turn) (int, error) {
	if len(turns) == 0 {
		return len("[]"), nil
	}
	if cache == nil {
		encoded, err := transcriptWindowMarshal(turns)
		if err != nil {
			return 0, fmt.Errorf("marshal transcript window turns: %w", err)
		}
		return len(encoded), nil
	}
	total := 1 + len(turns)
	for i := range turns {
		size, err := cache.turnSize(turns[i])
		if err != nil {
			return 0, fmt.Errorf("marshal transcript window turns: %w", err)
		}
		total += size
	}
	return total, nil
}

func validateSourceItemContinuation(result transcriptItemCandidateResult, candidates []appitempaging.TranscriptItemCandidate) error {
	cursor := result.Candidates.OlderCursor
	if cursor == "" {
		if !result.Exhausted && len(candidates) == 0 {
			return errors.New("transcript item source reports a non-exhausted empty page")
		}
		return nil
	}
	if len(candidates) == 0 {
		return errors.New("transcript item source returned a cursor without candidates")
	}
	if result.Exhausted {
		return errors.New("transcript item source returned an older cursor after exhaustion")
	}
	if result.Identity.ThreadRef != "" || result.Identity.Incarnation != "" || result.Identity.ProjectionVersion != 0 {
		before, err := appitempaging.DecodeCursor(cursor, result.Identity)
		if err != nil {
			return fmt.Errorf("transcript item source cursor disagrees with identity: %w", err)
		}
		if before != candidates[0].Position {
			return errors.New("transcript item source cursor disagrees with first candidate")
		}
	}
	return nil
}

func packedOlderCursor(result transcriptItemCandidateResult, before appwire.ThreadItemPosition, older bool) (string, error) {
	if !older {
		return "", nil
	}
	if result.Identity.ThreadRef != "" || result.Identity.Incarnation != "" || result.Identity.ProjectionVersion != 0 {
		cursor, err := appitempaging.EncodeCursor(result.Identity, before)
		if err != nil {
			return "", fmt.Errorf("encode transcript item cursor: %w", err)
		}
		return cursor, nil
	}
	if result.Candidates.OlderCursor == "" {
		return "", errors.New("transcript item source has older candidates without cursor identity")
	}
	return "", errLegacyItemSourceUnpageable
}

// errLegacyItemSourceUnpageable refuses paging a legacy transcript item
// source whose page carries no cursor identity.
var errLegacyItemSourceUnpageable = errors.New("legacy transcript item source cannot page without cursor identity")

func packedResultSize[T any](response T) error {
	_, err := packedResultSizeValue(response)
	return err
}

func packedResultSizeValue[T any](response T) (int, error) {
	encoded, err := json.Marshal(response)
	if err != nil {
		return 0, fmt.Errorf("marshal enriched transcript item result: %w", err)
	}
	return len(encoded), nil
}
