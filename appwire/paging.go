package appwire

import (
	"strconv"
	"strings"
)

const TranscriptItemPageLimit = 40

// TranscriptItemPageMax is the largest full or fragment page a view-aware
// request accepts. A hub clamps peers without HistoryOutlineV1 to
// TranscriptItemPageLimit.
const TranscriptItemPageMax = 200

const (
	// OutlineTranscriptItemPageLimit is the default outline page size.
	OutlineTranscriptItemPageLimit = 1000
	// OutlineTranscriptItemPageMax bounds one outline page.
	OutlineTranscriptItemPageMax = 2000
)

// MaxPendingAskPageLimit bounds a pending-ask page. Its whole Manager response,
// including the clamped row, is measured against the 256 KiB read cap.
const MaxPendingAskPageLimit = 3139

// NormalizeTranscriptItemLimit applies the item-mode default and maximum. A
// non-positive request means the protocol default; positive values are bounded
// by the public page maximum. The returned limit is valid only when the error
// is nil; on error it is zero and must not be used.
func NormalizeTranscriptItemLimit(limit int) (int, error) {
	if limit <= 0 {
		return TranscriptItemPageLimit, nil
	}
	if limit > TranscriptItemPageLimit {
		return 0, InvalidParams("itemLimit must be between 1 and " + strconv.Itoa(TranscriptItemPageLimit))
	}
	return limit, nil
}

// NormalizeTranscriptItemLimitForView applies the item-mode default and
// maximum for the requested view. An outline view defaults to 1000 and accepts
// up to 2000; full and fragment views default to 40 and accept up to 200; an
// empty view keeps the legacy 40 default and maximum. A non-positive request
// means the view's default, except that an outline view rejects a negative
// limit; every view rejects a limit above its maximum. The returned limit is
// valid only when the error is nil; on error it is zero and must not be used.
func NormalizeTranscriptItemLimitForView(limit int, itemsView string) (int, error) {
	if itemsView == "" {
		return NormalizeTranscriptItemLimit(limit)
	}
	def, pageMax := TranscriptItemPageLimit, TranscriptItemPageLimit
	switch itemsView {
	case ItemsViewOutline:
		def, pageMax = OutlineTranscriptItemPageLimit, OutlineTranscriptItemPageMax
	case string(TurnItemsViewFull), string(TurnItemsViewFragment):
		pageMax = TranscriptItemPageMax
	}
	if limit < 0 && itemsView == ItemsViewOutline {
		return 0, InvalidParams("itemLimit must not be negative")
	}
	if limit <= 0 {
		return def, nil
	}
	if limit > pageMax {
		return 0, InvalidParams("itemLimit must be between 1 and " + strconv.Itoa(pageMax))
	}
	return limit, nil
}

// IsPendingAskPage distinguishes a page from an ordinary metadata read. Zero
// revisions, offsets and limits remain present through their pointer fields.
func (p ThreadReadParams) IsPendingAskPage() bool {
	return p.ExpectedAskRevision != nil || p.ExpectedAskBootGeneration != "" || p.Offset != nil || p.Limit != nil
}

// ValidateThreadReadParams validates transcript limits and the separate ask page
// grammar. A page never establishes a history window or subscription.
func ValidateThreadReadParams(params ThreadReadParams) error {
	if params.FetchCursor != "" {
		if (params.ThreadID == "") == (params.Ref == "") || params.ThreadContentParams != (ThreadContentParams{}) || params.IncludeTurns || params.ItemsView != "" || params.Subscribe || params.ReplaceSubscription || params.ItemLimit != 0 || params.TurnWindow != nil || len(params.ItemTypes) != 0 || params.PreviewBytes != 0 || params.MessageBytes != 0 || params.WindowBudgetBytes != 0 || params.RequestGeneration != 0 || params.HeldSnapshot != nil || params.LiveOnly || params.AnswerContinuation != nil || params.WindowTransfer != nil {
			return InvalidParams("fetchCursor requires one target and no read options")
		}
		return nil
	}
	if params.ItemsView == ItemsViewOutline {
		// An outline page is a newest-first metadata window over the whole
		// thread; every selector below asks a different question.
		if params.Selection() != 0 || params.TurnWindow != nil || params.AnswerContinuation != nil || params.IsPendingAskPage() {
			return InvalidParams("itemsView outline cannot be combined with a content selection, turn window, answer continuation, or pending ask page")
		}
	}
	if err := ValidateThreadWindowParams(params.ThreadWindowParams, params.ItemLimit); err != nil {
		return err
	}
	if params.WindowTransfer != nil {
		// A transfer resumes a bounded window transfer page inside the one turn
		// it names; it has no meaning without that exact selector.
		if params.TurnWindow == nil || params.TurnWindow.Turn == "" || params.TurnWindow.Turn != params.WindowTransfer.TurnID {
			return InvalidParams("windowTransfer requires the turn its turnWindow names")
		}
	}
	if params.IsPendingAskPage() {
		if err := ValidateAskFence(params.ExpectedAskRevision, params.ExpectedAskBootGeneration); err != nil {
			return err
		}
		if strings.TrimSpace(params.Ref) == "" || params.ExpectedAskRevision == nil {
			return InvalidParams("pending ask pages require a ref and an observed ask pair")
		}
		if params.Subscribe || params.ReplaceSubscription || params.IncludeTurns || params.HeldSnapshot != nil || params.AnswerContinuation != nil || params.TurnWindow != nil {
			return InvalidParams("pending ask pages cannot subscribe or request history")
		}
	}
	_, err := NormalizeTranscriptItemLimitForView(params.ItemLimit, params.ItemsView)
	return err
}

// ValidateThreadWindowParams validates the additive Manager window grammar.
// A zero value is the legacy request shape and keeps its existing meaning.
func ValidateThreadWindowParams(params ThreadWindowParams, itemLimit int) error {
	if params.TurnWindow == nil {
		if len(params.ItemTypes) != 0 || params.PreviewBytes != 0 || params.MessageBytes != 0 || params.WindowBudgetBytes != 0 {
			return InvalidParams("window selectors require turnWindow")
		}
		return nil
	}
	window := params.TurnWindow
	forms := 0
	for _, present := range []bool{window.Latest != 0, window.Turn != "", window.Since != "", window.Before != nil} {
		if present {
			forms++
		}
	}
	if forms != 1 {
		return InvalidParams("turnWindow requires exactly one window form")
	}
	if window.Latest < 0 || window.Latest > 0 && window.Limit != 0 {
		return InvalidParams("latest requires a positive count and no limit")
	}
	if window.Turn != "" && window.Limit != 0 {
		return InvalidParams("turn requires an id and no limit")
	}
	if window.Since != "" && window.Limit <= 0 {
		return InvalidParams("since requires a positive limit")
	}
	if window.Before != nil && (window.Before.TurnID == "" || window.Before.Limit <= 0 || window.Limit != 0) {
		return InvalidParams("before requires a turn id and positive limit")
	}
	if params.PreviewBytes < 0 || params.MessageBytes < 0 || params.WindowBudgetBytes < 0 {
		return InvalidParams("window byte bounds must be nonnegative")
	}
	if itemLimit < 0 || itemLimit > TranscriptItemPageLimit {
		return InvalidParams("windowed itemLimit must be between 0 and " + strconv.Itoa(TranscriptItemPageLimit))
	}
	for _, itemType := range params.ItemTypes {
		switch itemType {
		case "messages", "agentMessage", "userMessage", "steering", "reasoning", "systemMessage", "commandExecution":
		default:
			return InvalidParams("unknown transcript item type")
		}
	}
	return nil
}

// ValidateThreadTurnsListParams validates the item-only transcript list cursor
// and limit.
func ValidateThreadTurnsListParams(params ThreadTurnsListParams) error {
	if params.ItemsView == ItemsViewOutline {
		if params.Selection() != 0 || params.TurnWindow != nil {
			return InvalidParams("itemsView outline cannot be combined with a content selection or turn window")
		}
	}
	if err := ValidateThreadWindowParams(params.ThreadWindowParams, params.ItemLimit); err != nil {
		return err
	}
	// A before boundary with no cursor pages before it in the thread's current
	// transcript.
	if params.Cursor == "" && params.Before == nil && params.TurnWindow == nil {
		// Do not reword: remoteCursorlessBeforeRefusal in
		// cmd/evener-hub/internal/appsource/remote_hub_source.go matches this text
		// to recognize a remote hub that predates the before field.
		return InvalidParams("cursor or before is required for thread/turns/list")
	}
	// A cursor that is present must be one.
	if (params.Cursor != "" && strings.TrimSpace(params.Cursor) == "") || isLegacyNumericCursor(params.Cursor) {
		return InvalidParams("cursor must be an opaque item cursor")
	}
	_, err := NormalizeTranscriptItemLimitForView(params.ItemLimit, params.ItemsView)
	return err
}

// MaxThreadHistoryItemsFetchPositions bounds one history items fetch. The
// request is a body hydration step behind a window the client already holds,
// not a paging mechanism, so its position list stays small.
const MaxThreadHistoryItemsFetchPositions = 64

// ValidateThreadHistoryItemsFetchParams validates one history items fetch: a
// non-empty incarnation fences every position to one history line, and the
// request names exactly the thread it addresses without read options.
func ValidateThreadHistoryItemsFetchParams(params ThreadHistoryItemsFetchParams) error {
	if strings.TrimSpace(params.Incarnation) == "" {
		return InvalidParams("history items fetch requires an incarnation")
	}
	if len(params.Positions) == 0 || len(params.Positions) > MaxThreadHistoryItemsFetchPositions {
		return InvalidParams("history items fetch requires between 1 and " + strconv.Itoa(MaxThreadHistoryItemsFetchPositions) + " positions")
	}
	if strings.TrimSpace(params.Ref) == "" && strings.TrimSpace(params.ThreadID) == "" {
		return InvalidParams("history items fetch requires a ref or thread id")
	}
	return nil
}

func isLegacyNumericCursor(cursor string) bool {
	cursor = strings.TrimSpace(cursor)
	if cursor == "" {
		return false
	}
	if cursor[0] == '+' || cursor[0] == '-' {
		cursor = cursor[1:]
	}
	if cursor == "" {
		return false
	}
	for i := 0; i < len(cursor); i++ {
		if cursor[i] < '0' || cursor[i] > '9' {
			return false
		}
	}
	return true
}

// ValidateTranscriptItemTurns verifies the mandatory metadata on an item-mode
// turn fragment. It deliberately does not impose ordering or uniqueness; those
// source invariants belong to the atomic pager.
func ValidateTranscriptItemTurns(turns []Turn) error {
	for _, turn := range turns {
		if turn.ItemsView != TurnItemsViewFragment {
			return InvalidParams("item-mode turns must use itemsView \"fragment\"")
		}
		for _, item := range turn.Items {
			if item.TranscriptKey == "" {
				return InvalidParams("item-mode items require transcriptKey")
			}
			if item.Position == nil {
				return InvalidParams("item-mode items require position")
			}
		}
	}
	return nil
}

// ValidateThreadReadItemResponse verifies an item-mode read response before it
// is sent to a client.
func ValidateThreadReadItemResponse(response ThreadReadResponse) error {
	return ValidateTranscriptItemTurns(response.Thread.Turns)
}

// ValidateThreadTurnsListItemResponse verifies an item-mode list response
// before it is sent to a client.
func ValidateThreadTurnsListItemResponse(response ThreadTurnsListResponse) error {
	return ValidateTranscriptItemTurns(response.Data)
}
