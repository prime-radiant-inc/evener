package transcriptindex

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appitempaging"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

// readFixtureFile strictly decodes a transcript the way the whole-file readers
// do: blank lines are skipped, an unterminated tail is dropped. An entry line
// a fixture deliberately corrupted (corruptEntryLine) takes its place as a
// zero turn, its decode error in unreadable at the same index; any other line
// that does not decode fails the test.
func readFixtureFile(t testing.TB, path string) (transcript.Header, []schema.Turn, map[int]error) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck // read-only
	reader := bufio.NewReaderSize(transcript.SettledReader(f), 64<<10)
	var header transcript.Header
	var entries []schema.Turn
	unreadable := map[int]error{}
	headerRead := false
	for {
		line, complete, _, err := transcript.ReadLine(reader, transcript.DefaultMaxLineBytes)
		if err != nil {
			t.Fatal(err)
		}
		if !complete {
			break
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		if !headerRead {
			if header, err = transcript.DecodeHeader(line); err != nil {
				t.Fatal(err)
			}
			headerRead = true
			continue
		}
		entry, err := transcript.DecodeEntry(line)
		if err != nil {
			if !bytes.Contains(line, []byte(deliberatelyUnreadable)) {
				t.Fatalf("fixture entry %d does not decode: %v", len(entries), err)
			}
			unreadable[len(entries)] = err
		}
		entries = append(entries, entry.Turn)
	}
	return header, entries, unreadable
}

// referenceTurn is one turn of the reference projection, with what the
// candidate list needs beside the wire turn: the model for cost, and the
// turn's identity (its index), which two turns sharing an id keep apart.
type referenceTurn struct {
	turn  appwire.Turn
	model string
}

// referenceProjection is the whole-file projection the index reproduces,
// written directly over the whole entry list rather than through the index's
// builder. Legacy entries follow today's rules: the production grouping,
// per-entry projection, call-id merge and turn stamp. New-format entries
// follow the read model's: turns by TurnID in first-appearance order, status
// from the latest completion or reopen, each tool result folded into the call
// of the same id in its turn's latest ASSISTANT entry with tool calls,
// communicate messages that echo that entry's last text run dropped, and fold
// copies passed over. Every item is keyed by the entry and content part that
// opened it and versioned by the latest entry that contributed to it.
func referenceProjection(t testing.TB, path string) []referenceTurn {
	t.Helper()
	out, _ := referenceProjectionAndRegistry(t, path)
	return out
}

// referenceProjectionAndRegistry is referenceProjection plus the
// ToolCallRegistry state the scan ended on, which flushProjection needs to
// reproduce a trailing unpaired communicate call.
func referenceProjectionAndRegistry(t testing.TB, path string) ([]referenceTurn, *apptranscript.ToolCallRegistry) {
	t.Helper()
	header, entries, unreadable := readFixtureFile(t, path)
	type turnState struct {
		id        string
		legacy    bool
		entries   []schema.Turn // legacy: the group's entries, for its stamp
		items     []appwire.ThreadItem
		positions []appwire.ThreadItemPosition
		entryIdx  []int
		calls     map[string]int // legacy: call id -> item
		version   uint64
		model     string
		// New format.
		execution  bool
		open       bool
		completion *schema.TurnCompletionInfo
		failure    *schema.Turn
		startedAt  *int64
		usage      llm.Usage
		// awaiting is the turn's latest ASSISTANT entry with tool calls:
		// each call id's first call there, its name, and the item it
		// projected (-1 for none).
		awaiting      *schema.Turn
		awaitingItem  map[string]int
		awaitingNames map[string]string
		awaitingEntry int
		// announced is the item of every call the turn's entries announced.
		announced []int
	}
	var turns []*turnState
	byID := map[string]*turnState{}
	var grouper apptranscript.TurnGrouper
	reg := &apptranscript.ToolCallRegistry{Names: map[string]string{}, CommRawArgs: map[string]string{}, CommAuthorship: map[string]*schema.TranscriptAuthorship{}}
	identityReg := &apptranscript.ToolCallRegistry{Names: map[string]string{}, CommRawArgs: map[string]string{}, CommAuthorship: map[string]*schema.TranscriptAuthorship{}}
	var lastShown *turnState // the turn of the item added last
	add := func(s *turnState, item appwire.ThreadItem, entryIndex, part int) int {
		lastShown = s
		item.Version = uint64(entryIndex)
		s.items = append(s.items, item)
		s.positions = append(s.positions, appwire.ThreadItemPosition{Entry: uint64(entryIndex), Item: uint32(part)})
		s.entryIdx = append(s.entryIdx, entryIndex)
		return len(s.items) - 1
	}
	// The end of a run interrupts every call of its turn that nothing completed
	// or interrupted before.
	interruptAwaited := func(s *turnState, version uint64) {
		for _, at := range s.announced {
			if s.items[at].CompletedAtEntry == 0 && s.items[at].Status != appwire.TurnStatusInterrupted {
				s.items[at].Status = appwire.TurnStatusInterrupted
				s.items[at].Version = version
			}
		}
	}
	// unanswered is the legacy calls no result has answered yet, oldest first,
	// whichever group announced them.
	type legacyCall struct {
		turn *turnState
		at   int
	}
	var unanswered []legacyCall
	// pending is the communicate calls no result has answered yet, of either
	// format, with the assistant text recorded last.
	lastText := reg
	pending := func() *apptranscript.ToolCallRegistry {
		all := apptranscript.ToolCallRegistry{CommRawArgs: maps.Clone(reg.CommRawArgs), CommAuthorship: maps.Clone(reg.CommAuthorship),
			LastAssistantText: lastText.LastAssistantText, LastAssistantTurnID: lastText.LastAssistantTurnID}
		maps.Copy(all.CommRawArgs, identityReg.CommRawArgs)
		maps.Copy(all.CommAuthorship, identityReg.CommAuthorship)
		return &all
	}
	// settle records the pending calls as items of the turn shown last, where
	// flushProjection shows them, and interrupts the legacy calls that still
	// run, once an entry ends their wait.
	settle := func(entryIndex int) {
		if lastShown == nil {
			return
		}
		for _, call := range unanswered {
			if item := &call.turn.items[call.at]; item.Status == appwire.TurnStatusInProgress {
				item.Status, item.Version = appwire.TurnStatusInterrupted, uint64(entryIndex)
			}
		}
		at := lastShown.positions[len(lastShown.positions)-1]
		wire := []appwire.Turn{{ID: lastShown.id, Items: []appwire.ThreadItem{{Position: &at}}}}
		if apptranscript.FlushUnpairedCommunicates(&wire, pending()) {
			placeFlushed(wire[0].ID, wire[0].Items, 1)
			for _, item := range wire[0].Items[1:] {
				n := add(lastShown, item, entryIndex, 0)
				lastShown.positions[n] = *item.Position
			}
		}
		for _, reg := range []*apptranscript.ToolCallRegistry{reg, identityReg} {
			clear(reg.CommRawArgs)
			clear(reg.CommAuthorship)
		}
	}
	for i, entry := range entries {
		entryIndex := i + 1
		if decodeErr, ok := unreadable[i]; ok {
			// A turn of its own holding one error notice; it closes the
			// legacy group before it.
			grouper = apptranscript.TurnGrouper{}
			s := &turnState{id: fmt.Sprintf("turn_unreadable_%d", i), version: uint64(entryIndex)}
			turns = append(turns, s)
			add(s, appwire.ThreadItem{
				Type:        "systemMessage",
				ID:          fmt.Sprintf("item_unreadable_%d", i),
				Description: "Unreadable transcript entry",
				Text:        fmt.Sprintf("transcript entry %d could not be read: %s", i, decodeErr),
				Status:      appwire.TurnStatusCompleted,
				EventKind:   appwire.ThreadItemEventKindError,
			}, entryIndex, 0)
			continue
		}
		if entry.Format != schema.TurnFormatIdentity {
			if entry.Kind.TranscriptOnly() {
				continue // takes an entry index, and nothing else
			}
			id, isNew := grouper.Place(&entry, entryIndex)
			if isNew {
				if apptranscript.EndsWaitForResults(&entry) {
					settle(entryIndex)
				}
				turns = append(turns, &turnState{id: id, legacy: true, calls: map[string]int{}})
			}
			s := turns[len(turns)-1]
			s.entries = append(s.entries, entry)
			s.version = uint64(entryIndex)
			if entry.Model != "" {
				s.model = entry.Model
			}
			items, parts := apptranscript.ProjectTurnParts(id, entryIndex, entry, reg, nil, apptranscript.ToolResultOutputImages)
			if reg.LastAssistantTurnID == id {
				lastText = reg
			}
			isResult := entry.Kind == schema.TurnTool || entry.Kind == schema.TurnToolResults
			for j, item := range items {
				if apptranscript.MergesByCallID(item) {
					call := legacyCall{turn: s, at: len(s.items)}
					at, known := s.calls[item.CallID]
					if known {
						call.at = at
					} else if isResult {
						// A result of another group completes the latest call
						// of its id that still misses one.
						for _, earlier := range unanswered {
							if earlier.turn.items[earlier.at].CallID == item.CallID {
								call, known = earlier, true
							}
						}
					}
					unanswered = slices.DeleteFunc(unanswered, func(c legacyCall) bool { return c == call })
					if !isResult {
						unanswered = append(unanswered, call)
					}
					if known {
						target := &call.turn.items[call.at]
						completedAt := target.CompletedAtEntry
						*target = apptranscript.MergeThreadItems(*target, item)
						target.Version, target.CompletedAtEntry = uint64(entryIndex), completedAt
						if isResult {
							target.CompletedAtEntry = uint64(entryIndex)
						}
						continue
					}
					s.calls[item.CallID] = len(s.items)
				}
				add(s, item, entryIndex, parts[j])
			}
			continue
		}
		if entry.OriginalOrdinal != nil {
			continue // a fold copy: its original already projected
		}
		grouper = apptranscript.TurnGrouper{}
		s := byID[entry.TurnID]
		if s == nil {
			if apptranscript.EndsWaitForResults(&entry) {
				settle(entryIndex)
			}
			execution := entry.TurnKind == schema.TurnSpanExecution || entry.TurnKind == ""
			s = &turnState{id: entry.TurnID, execution: execution, open: execution}
			turns = append(turns, s)
			byID[entry.TurnID] = s
		}
		s.version = uint64(entryIndex)
		if entry.Model != "" {
			s.model = entry.Model
		}
		if s.startedAt == nil && !entry.Timestamp.IsZero() {
			ms := entry.Timestamp.UnixMilli()
			s.startedAt = &ms
		}
		s.usage = s.usage.Add(entry.Usage)
		switch entry.Kind {
		case schema.TurnCompletion:
			if s.execution {
				info := schema.TurnCompletionInfo{}
				if entry.Completion != nil {
					info = *entry.Completion
				}
				s.open, s.completion = false, &info
				if info.AcceptedCommunicateCallID != "" {
					// The builder records the completion as a contributor of
					// the accepted delivery's item, which advances its version.
					for at := range s.items {
						if s.items[at].CallID == info.AcceptedCommunicateCallID {
							s.items[at].Version = uint64(entryIndex)
						}
					}
				}
				interruptAwaited(s, uint64(entryIndex))
			}
		case schema.TurnReopen:
			if s.execution {
				s.open, s.completion = true, nil
				interruptAwaited(s, uint64(entryIndex))
			}
		case schema.TurnFailure:
			failure := entry
			s.failure = &failure
		}
		seed := map[string]string{}
		if entry.Kind == schema.TurnTool || entry.Kind == schema.TurnToolResults {
			for _, part := range entry.Message.Content {
				if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.Name == "" {
					if name, ok := s.awaitingNames[part.ToolResult.ToolCallID]; ok {
						seed[part.ToolResult.ToolCallID] = name
					}
				}
			}
		}
		echoes := false
		if entry.Kind == schema.TurnCommunicate && entry.Communicate != nil && s.awaiting != nil {
			if _, announced := s.awaitingNames[entry.Communicate.CallID]; announced {
				echoText := apptranscript.AssistantEchoText(*s.awaiting)
				echoes = echoText != "" && apptranscript.EchoesAssistantText(echoText, entry.Communicate.Message)
			}
		}
		if echoes {
			reason := entry.Communicate.EndReason
			if reason == "" && entry.Communicate.EndTurn {
				reason = "done"
			}
			for at := len(s.items) - 1; at >= 0; at-- {
				if s.items[at].Type == "agentMessage" && strings.TrimSpace(s.items[at].Text) != "" {
					s.items[at].CallID = entry.Communicate.CallID
					s.items[at].Observation = &appwire.SessionObservationMetadata{
						TurnID: s.id, EndTurn: entry.Communicate.EndTurn, EndReason: reason,
						CausalKnown: entry.CausalKnown, Causal: entry.Causal,
					}
					s.items[at].Version = uint64(entryIndex)
					break
				}
			}
			continue
		}
		identityReg.Names = seed
		items, parts := apptranscript.ProjectEntryParts(s.id, entryIndex, entry, identityReg, nil, apptranscript.ToolResultOutputImages)
		identityReg.Names = nil
		if identityReg.LastAssistantTurnID == s.id {
			lastText = identityReg
		}
		added := map[int]int{} // part -> item
		for j, item := range items {
			if entry.Kind == schema.TurnTool || entry.Kind == schema.TurnToolResults {
				if at, ok := s.awaitingItem[item.CallID]; ok && at >= 0 && apptranscript.MergesByCallID(item) {
					// The call keeps its id and round through its results.
					call := s.items[at]
					s.items[at] = apptranscript.MergeThreadItems(call, item)
					s.items[at].ID, s.items[at].RoundID, s.items[at].Version = call.ID, call.RoundID, uint64(entryIndex)
					// How a run ended the call outlasts the results
					// recorded for it afterwards.
					if call.Status == appwire.TurnStatusInterrupted {
						s.items[at].Status = call.Status
					}
					s.items[at].CompletedAtEntry = uint64(entryIndex)
					continue
				}
			}
			added[parts[j]] = add(s, item, entryIndex, parts[j])
			if entry.Kind != schema.TurnTool && entry.Kind != schema.TurnToolResults && apptranscript.MergesByCallID(item) {
				s.announced = append(s.announced, added[parts[j]])
			}
		}
		if entry.Kind == schema.TurnAssistant {
			calls := map[string]int{}
			names := map[string]string{}
			for part, content := range entry.Message.Content {
				if content.Kind != llm.ContentToolCall || content.ToolCall == nil {
					continue
				}
				if _, seen := calls[content.ToolCall.ID]; seen {
					continue
				}
				at, ok := added[part]
				if !ok {
					at = -1
				}
				calls[content.ToolCall.ID], names[content.ToolCall.ID] = at, content.ToolCall.Name
			}
			if len(calls) > 0 {
				awaiting := entry
				s.awaiting, s.awaitingItem, s.awaitingNames, s.awaitingEntry = &awaiting, calls, names, entryIndex
			}
		}
	}
	var out []referenceTurn
	launchPrompt := ""
	if strings.TrimSpace(header.SystemPrompt) == "" {
		launchPrompt = schema.LaunchSystemPromptBesideTranscript(path)
	}
	if prelude := apptranscript.PreludeTurn(header, launchPrompt); prelude != nil {
		for i := range prelude.Items {
			position := appwire.ThreadItemPosition{Entry: 0, Item: uint32(i)}
			prelude.Items[i].Position = &position
			prelude.Items[i].TranscriptKey = fmt.Sprintf("apptranscript-item-v2:prelude:header:%d", i)
		}
		out = append(out, referenceTurn{turn: *prelude})
	}
	for _, s := range turns {
		turn := appwire.Turn{ID: s.id, ItemsView: appwire.TurnItemsViewFull, Status: appwire.TurnStatusCompleted, Version: s.version}
		for j := range s.items {
			position := s.positions[j]
			s.items[j].TurnID = s.id
			s.items[j].Position = &position
			s.items[j].TranscriptKey = ItemKey(s.id, position)
		}
		turn.Items = s.items
		if s.legacy {
			apptranscript.StampGroupedTurn(&turn, s.entries)
		} else {
			switch {
			case !s.execution:
			case s.open:
				turn.Status = appwire.TurnStatusInProgress
			case s.completion.Status == schema.TurnFailed:
				turn.Status = appwire.TurnStatusFailed
				if s.failure != nil {
					apptranscript.StampTurnFailure(&turn, *s.failure)
				}
			case s.completion.Status == schema.TurnInterrupted:
				turn.Status = appwire.TurnStatusInterrupted
			}
			if s.execution && !s.open {
				duration := s.completion.DurationMS
				turn.DurationMS = &duration
				if !s.completion.CompletedAt.IsZero() {
					completedAt := s.completion.CompletedAt.UnixMilli()
					turn.CompletedAt = &completedAt
				}
			}
			turn.StartedAt = s.startedAt
			turn.Usage = appwire.EvenerUsageFromLLM(s.usage)
		}
		out = append(out, referenceTurn{turn: turn, model: s.model})
	}
	return out, pending()
}

// flushProjection is projection plus a communicate call the transcript ends
// on with no result yet, matching what every production reader does
// (server/appwire_turns.go, cmd/evener-hub/app_threadread.go): reg still
// holds its CommRawArgs, and FlushUnpairedCommunicates appends the delivered
// message to the last WIRE-VISIBLE turn (a production turns list never
// carries one with no items yet, unlike allTurns/candidatesOf's raw
// projection). Reposition the flushed item(s) into this package's v2 scheme
// — FlushUnpairedCommunicates's own dense count is production's v1 contract,
// not a safe v2 position (see remapFlushPositions) — the same remap
// pendingFlush applies, so the oracle cannot mask the same collision the
// index would otherwise reproduce.
//
// Deliberately not folded into referenceProjection itself: ChangedSince never
// sees a flushed item (it has no itemRecord or update-log entry to begin
// with), so updates_test.go's candidatesOf/shownTurns/allTurns compare
// against the unflushed projection, matching that ground truth. Only
// referenceCandidates/referenceTurns — checked against Latest/Before, which
// do include the flush — apply it, on a copy so they never mutate the
// projection those other callers share.
func flushProjection(reg *apptranscript.ToolCallRegistry, projection []referenceTurn) []referenceTurn {
	out := append([]referenceTurn(nil), projection...)
	// lastShown is the turn the transcript's tail item belongs to: the turn
	// of the item with the highest Position, not the slot latest in display
	// order and not the turn whose Version (the latest entry that
	// contributed to it) is highest. A shared turn ID two non-adjacent
	// entries revisit (a gap-turn samples cycle back to, or recovery's
	// TurnReopen) keeps its first-appearance slot, so a slice walk from the
	// end would land on whatever turn happens to sit after that slot instead
	// of the one the file's last entry actually touched. And Version alone
	// overshoots the other way: an entry that revisits a turn without adding
	// an item (TURN_COMPLETION, TURN_REOPEN) still bumps that turn's Version,
	// which can leave it higher than a turn with genuinely later items — so
	// comparing Versions can pick a turn whose last item is not the file's
	// last item at all. candidatesOf's own position sort is ground truth for
	// "the file's last item": take its last entry's turn, matching
	// production's lastCandidate, which finds the last recorded ITEM by
	// table position, never by a turn-summary scalar.
	lastShown := -1
	if candidates := candidatesOf(out); len(candidates) > 0 {
		lastID := candidates[len(candidates)-1].TurnID
		for i, rt := range out {
			if rt.turn.ID == lastID {
				lastShown = i
				break
			}
		}
	}
	if lastShown < 0 {
		return out
	}
	last := out[lastShown]
	wireTurns := []appwire.Turn{last.turn}
	before := len(last.turn.Items)
	if apptranscript.FlushUnpairedCommunicates(&wireTurns, reg) {
		placeFlushed(wireTurns[0].ID, wireTurns[0].Items, before)
		last.turn = wireTurns[0]
		out[lastShown] = last
	}
	return out
}

// placeFlushed puts the flushed items, items[from:], at the reserved positions
// after the item before them: of that item's entry, or of the next one when
// that item was itself flushed.
func placeFlushed(turnID string, items []appwire.ThreadItem, from int) {
	if items[from-1].Position.Item > 1<<31 {
		for i := from; i < len(items); i++ {
			items[i].Position.Entry++
		}
	}
	remapFlushPositions(turnID, items[from:])
}

// referenceTurns is the reference projection's wire turns that hold items:
// the turns a reader sees.
func referenceTurns(t testing.TB, path string) []appwire.Turn {
	t.Helper()
	projection, reg := referenceProjectionAndRegistry(t, path)
	return shownTurns(flushProjection(reg, projection))
}

func shownTurns(projection []referenceTurn) []appwire.Turn {
	var turns []appwire.Turn
	for _, turn := range projection {
		if len(turn.turn.Items) > 0 {
			turns = append(turns, turn.turn)
		}
	}
	return turns
}

// allTurns is every turn of the projection, including those with no items
// yet, whose summaries an index still updates.
func allTurns(projection []referenceTurn) []appwire.Turn {
	var turns []appwire.Turn
	for _, turn := range projection {
		turns = append(turns, turn.turn)
	}
	return turns
}

// referenceCandidates is the reference projection as the chronological
// candidate list a window read returns: items in position order, each
// candidate's Turn carrying no items, and HasEarlierItems/HasLaterItems
// reporting whether any other item of the same logical turn comes before or
// after it. A turn a later entry reopens is one logical turn across items that
// are not physically adjacent.
func referenceCandidates(t testing.TB, path string) []appitempaging.TranscriptItemCandidate {
	t.Helper()
	projection, reg := referenceProjectionAndRegistry(t, path)
	return candidatesOf(flushProjection(reg, projection))
}

func candidatesOf(projection []referenceTurn) []appitempaging.TranscriptItemCandidate {
	var candidates []appitempaging.TranscriptItemCandidate
	var turnOf []int // each candidate's turn, by index
	for i, turn := range projection {
		scalars := turn.turn
		scalars.Items = nil
		for _, item := range turn.turn.Items {
			candidates = append(candidates, appitempaging.TranscriptItemCandidate{
				TurnID: scalars.ID, Turn: scalars, Item: item, Position: *item.Position, Model: turn.model,
			})
			turnOf = append(turnOf, i)
		}
	}
	order := make([]int, len(candidates))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		pa, pb := candidates[a].Position, candidates[b].Position
		return cmp.Or(cmp.Compare(pa.Entry, pb.Entry), cmp.Compare(pa.Item, pb.Item))
	})
	sorted := make([]appitempaging.TranscriptItemCandidate, len(order))
	for i, at := range order {
		sorted[i] = candidates[at]
		sorted[i].HasEarlierItems = slices.ContainsFunc(order[:i], func(before int) bool { return turnOf[before] == turnOf[at] })
		sorted[i].HasLaterItems = slices.ContainsFunc(order[i+1:], func(after int) bool { return turnOf[after] == turnOf[at] })
	}
	return sorted
}

// stripPositions clears what today's projection lacks: positions, keys and
// versions.
func stripPositions(turns []appwire.Turn) []appwire.Turn {
	for i := range turns {
		turns[i].Version = 0
		for j := range turns[i].Items {
			turns[i].Items[j].Position = nil
			turns[i].Items[j].TranscriptKey = ""
			turns[i].Items[j].Version = 0
			turns[i].Items[j].CompletedAtEntry = 0
		}
	}
	return turns
}

func dump(v any) string {
	data, _ := json.MarshalIndent(v, "", "  ")
	return string(data)
}

func TestReferenceEqualsTodaysFileProjectionApartFromPositions(t *testing.T) {
	for _, fx := range fixtures() {
		if !fx.legacy() {
			continue // today's projection has no new-format rules
		}
		t.Run(fx.name, func(t *testing.T) {
			path := writeFixture(t, fx)
			reg := apptranscript.NewToolCallRegistry()
			todayProj, err := apptranscript.ItemTurnProjectionFromFile(path, transcript.DefaultMaxLineBytes, func(turn schema.Turn, turnID string, entryIndex int) []appwire.ThreadItem {
				items, _ := apptranscript.ProjectTurnParts(turnID, entryIndex, turn, reg, nil, apptranscript.ToolResultOutputImages)
				return items
			})
			if err != nil {
				t.Fatal(err)
			}
			today := todayProj.Turns
			// Every production caller flushes after projecting (e.g.
			// server/appwire_turns.go's appTurnProjectionFromTranscriptFile);
			// ItemTurnsFromFile alone does not, so match that here too.
			apptranscript.FlushUnpairedCommunicates(&today, reg)
			reference := referenceTurns(t, path)
			if len(reference) == 0 {
				t.Fatal("fixture projected no turns")
			}
			if !reflect.DeepEqual(stripPositions(today), stripPositions(reference)) {
				t.Fatalf("reference diverges from today's projection:\ntoday: %s\nref:   %s", dump(today), dump(reference))
			}
		})
	}
}

// TestFixturesCoverTheShapes guards the corpus itself: each legacy shape the
// index has to reproduce is present in the "everything" fixture's reference.
func TestFixturesCoverTheShapes(t *testing.T) {
	all := fixtures()
	path := writeFixture(t, all[len(all)-1])
	var outputImage, resolvedName, threeContributors, failedWithError, interrupted, prelude bool
	for _, turn := range referenceTurns(t, path) {
		prelude = prelude || turn.ID == appwire.SystemPreludeTurnID
		failedWithError = failedWithError || (turn.Status == appwire.TurnStatusFailed && turn.Error != nil && turn.Error.Message == "provider exploded")
		interrupted = interrupted || turn.Status == appwire.TurnStatusInterrupted
		for _, item := range turn.Items {
			outputImage = outputImage || len(item.OutputImages) > 0
			resolvedName = resolvedName || (item.CallID == "o2" && item.ToolName == "grep")
			threeContributors = threeContributors || (item.CallID == "r1" && item.Output == "fourth contributor" && item.ArgumentsJSON == `{"pattern":"x"}`)
		}
	}
	for name, covered := range map[string]bool{
		"output image": outputImage, "nameless result resolved from an earlier turn": resolvedName,
		"call with several contributor entries": threeContributors, "failed turn with error": failedWithError,
		"interrupted turn": interrupted, "prelude": prelude,
	} {
		if !covered {
			t.Errorf("fixture corpus no longer covers: %s", name)
		}
	}
}
