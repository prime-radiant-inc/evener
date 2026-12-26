package transcriptindex

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appitempaging"
	"primeradiant.com/evener/internal/apptranscript"
)

func newFormatFixture(t testing.TB, name string) fixture {
	t.Helper()
	for _, fx := range fixtures() {
		if fx.name == name {
			return fx
		}
	}
	t.Fatalf("no fixture %q", name)
	return fixture{}
}

// indexedCandidates indexes the fixture's first n lines (all of them when n
// is negative) and returns every candidate, oldest first.
func indexedCandidates(t testing.TB, fx fixture, n int) []appitempaging.TranscriptItemCandidate {
	t.Helper()
	if n >= 0 {
		fx.lines = fx.lines[:n]
	}
	x := openIndex(t, writeFixture(t, fx), t.TempDir())
	var all []appitempaging.TranscriptItemCandidate
	window, err := x.Latest(appwire.TranscriptItemPageLimit)
	for {
		if err != nil {
			t.Fatal(err)
		}
		all = append(window.Candidates, all...)
		if !window.HasOlder {
			return all
		}
		window, err = x.Before(window.Candidates[0].Position, appwire.TranscriptItemPageLimit)
	}
}

func turnOf(t testing.TB, candidates []appitempaging.TranscriptItemCandidate, turnID string) appwire.Turn {
	t.Helper()
	for _, c := range candidates {
		if c.TurnID == turnID {
			return c.Turn
		}
	}
	t.Fatalf("no item of turn %s", turnID)
	return appwire.Turn{}
}

func itemsOf(candidates []appitempaging.TranscriptItemCandidate, turnID string) []appwire.ThreadItem {
	var items []appwire.ThreadItem
	for _, c := range candidates {
		if c.TurnID == turnID {
			items = append(items, c.Item)
		}
	}
	return items
}

func TestOpenExecutionDisplaysInProgress(t *testing.T) {
	fx := newFormatFixture(t, "open and reclaimed")
	open := turnOf(t, indexedCandidates(t, fx, 2), "turn_m15")
	if open.Status != appwire.TurnStatusInProgress || open.CompletedAt != nil || open.DurationMS != nil {
		t.Fatalf("open execution = %s, want inProgress with no completion", dump(open))
	}
}

func TestReopenMarkerOpensACompletedTurnAgain(t *testing.T) {
	fx := newFormatFixture(t, "open and reclaimed")
	// Through turn_m16's reopen marker: it failed, then recovery reclaimed it.
	failed := turnOf(t, indexedCandidates(t, fx, 9), "turn_m16")
	if failed.Status != appwire.TurnStatusFailed || failed.DurationMS == nil || *failed.DurationMS != 100 {
		t.Fatalf("before the reopen = %s, want failed after 100 ms", dump(failed))
	}
	reopened := turnOf(t, indexedCandidates(t, fx, 10), "turn_m16")
	if reopened.Status != appwire.TurnStatusInProgress || reopened.CompletedAt != nil || reopened.DurationMS != nil || reopened.Error != nil {
		t.Fatalf("after the reopen = %s, want inProgress with no completion", dump(reopened))
	}
}

// reclaimedCompletionFigures are the end caps the "open and reclaimed"
// fixture records for its completed executions.
func reclaimedCompletionFigures() map[string]struct {
	duration, completedAt int64
} {
	return map[string]struct {
		duration, completedAt int64
	}{
		"turn_m15": {5000, fixtureClock.Add(45e9).UnixMilli()},
		"turn_m16": {2500, fixtureClock.Add(48e9).UnixMilli()},
	}
}

func TestReclaimedTurnTakesItsLastCompletion(t *testing.T) {
	candidates := indexedCandidates(t, newFormatFixture(t, "open and reclaimed"), -1)
	for turnID, want := range reclaimedCompletionFigures() {
		turn := turnOf(t, candidates, turnID)
		if turn.Status != appwire.TurnStatusCompleted || turn.Error != nil || turn.DurationMS == nil || *turn.DurationMS != want.duration || turn.CompletedAt == nil || *turn.CompletedAt != want.completedAt {
			t.Fatalf("%s = %s, want completed after %d ms at %d", turnID, dump(turn), want.duration, want.completedAt)
		}
	}
	if items := itemsOf(candidates, "turn_m15"); len(items) != 3 {
		t.Fatalf("reclaimed turn items = %s, want its input and both runs' answers", dump(items))
	}
}

func TestFailedExecutionAndItsRetry(t *testing.T) {
	candidates := indexedCandidates(t, newFormatFixture(t, "failed execution and retry"), -1)
	failed := turnOf(t, candidates, "turn_m13")
	if failed.Status != appwire.TurnStatusFailed || failed.Error == nil || failed.Error.Message != "model refused" || failed.Error.Title != "Provider error" {
		t.Fatalf("failed turn = %s, want failed with the TURN_FAILURE diagnostic", dump(failed))
	}
	if retry := turnOf(t, candidates, "turn_m14"); retry.Status != appwire.TurnStatusCompleted || retry.Error != nil {
		t.Fatalf("retry = %s, want its own completed turn", dump(retry))
	}
}

func TestDeliveryInsideAnExecutionIsItsOwnTurn(t *testing.T) {
	candidates := indexedCandidates(t, newFormatFixture(t, "delivery inside an execution"), -1)
	delivered := itemsOf(candidates, "t_delivery12")
	if len(delivered) != 1 || delivered[0].Type != "steering" || turnOf(t, candidates, "t_delivery12").Status != appwire.TurnStatusCompleted {
		t.Fatalf("delivery turn items = %s, want one completed steering item", dump(delivered))
	}
	var call, orphan, namedOrphan *appwire.ThreadItem
	for _, item := range itemsOf(candidates, "turn_m12") {
		switch item.CallID {
		case "d1":
			call = &item
		case "zz":
			orphan = &item
		case "zy":
			namedOrphan = &item
		}
	}
	// The call sits at the ASSISTANT entry (ordinal 1, part 1), completed by
	// the TOOL_RESULTS recorded after the delivery.
	if call == nil || call.Output != "listing" || call.Status != appwire.TurnStatusCompleted || *call.Position != (appwire.ThreadItemPosition{Entry: 2, Item: 1}) || call.Version != 4 {
		t.Fatalf("call item = %s, want the ASSISTANT call completed by its result", dump(call))
	}
	if orphan == nil || orphan.ToolName != "" || *orphan.Position != (appwire.ThreadItemPosition{Entry: 4, Item: 1}) {
		t.Fatalf("result with no call = %s, want its own nameless item at the result", dump(orphan))
	}
	if namedOrphan == nil || namedOrphan.ToolName != "grep" {
		t.Fatalf("named result with no call = %s, want its own item", dump(namedOrphan))
	}
}

func TestNewFormatItemsAndTurnsCarryVersions(t *testing.T) {
	fx := newFormatFixture(t, "new format session")
	candidates := indexedCandidates(t, fx, -1)
	var input, call, communicate *appitempaging.TranscriptItemCandidate
	for i, c := range candidates {
		switch {
		case c.Item.Type == "userMessage":
			input = &candidates[i]
		case c.Item.CallID == "f1":
			call = &candidates[i]
		case c.Item.CallID == "fk1":
			if c.Item.Type != "agentMessage" {
				t.Fatalf("the communicate call projected %s, want only its COMMUNICATE message", dump(c.Item))
			}
			communicate = &candidates[i]
		}
	}
	// Ordinals: 2 input, 3 assistant, 4 communicate, 5 results, 6 answer, 7 completion.
	if input == nil || input.Item.Version != 3 {
		t.Fatalf("input item = %s, want version 3", dump(input))
	}
	// The call keeps its opener's identity: id and round.
	if call == nil || call.Item.Version != 6 || call.Item.ToolName != "read_file" || call.Item.Output != "file body" || call.Item.RoundID != "r_10" || call.Item.ID != "item_tool_4_3" {
		t.Fatalf("call item = %s, want the nameless result folded in at version 6", dump(call))
	}
	if communicate == nil || communicate.Item.Text != "told" || communicate.Item.Version != 5 {
		t.Fatalf("communicate item = %s, want the delivered message at version 5", dump(communicate))
	}
	turn := call.Turn
	if turn.Version != 8 || turn.Status != appwire.TurnStatusCompleted || turn.DurationMS == nil || *turn.DurationMS != 4000 {
		t.Fatalf("turn = %s, want completed at version 8 after 4000 ms", dump(turn))
	}
	if turn.Usage == nil || turn.Usage.InputTokens != 14 || turn.Usage.TotalTokens != 20 || turn.Usage.CacheReadTokens != 2 {
		t.Fatalf("turn usage = %s, want both rounds summed", dump(turn.Usage))
	}
	if call.Model != "gpt-next" {
		t.Fatalf("candidate model = %q, want the turn's latest model", call.Model)
	}
}

func TestEchoingCommunicateProjectsNothing(t *testing.T) {
	items := itemsOf(indexedCandidates(t, newFormatFixture(t, "communicate echoes"), -1), "turn_m20")
	var texts []string
	for _, item := range items {
		if item.Type == "commandExecution" {
			t.Fatalf("a communicate call or result projected a tool item: %s", dump(item))
		}
		if item.Type == "agentMessage" {
			texts = append(texts, item.Text)
		}
	}
	if want := []string{"same words", "more", "other words"}; dump(texts) != dump(want) {
		t.Fatalf("messages = %q, want %q", texts, want)
	}
}

func TestFoldCopiesConsumeOnlyTheirOrdinal(t *testing.T) {
	fx := newFormatFixture(t, "fold copies")
	candidates := indexedCandidates(t, fx, -1)
	if items := itemsOf(candidates, "turn_m19"); len(items) != 3 {
		t.Fatalf("folded turn items = %s, want the originals only", dump(items))
	}
	if folded := turnOf(t, candidates, "turn_m19"); folded.Version != 4 {
		t.Fatalf("folded turn version = %d, want its completion's 4", folded.Version)
	}
	after := itemsOf(candidates, "t_gap19")
	if len(after) != 2 || after[1].Version != 9 || *after[1].Position != (appwire.ThreadItemPosition{Entry: 9}) {
		t.Fatalf("gap after the fold = %s, want the hook at entry ordinal 8", dump(after))
	}
}

func TestGapAndPreludeTurnsAreComplete(t *testing.T) {
	gaps := indexedCandidates(t, newFormatFixture(t, "gap turns"), -1)
	if items := itemsOf(gaps, "t_gap11"); len(items) != 3 {
		t.Fatalf("gap turn items = %s, want both hooks and the model switch", dump(items))
	}
	for _, id := range []string{"t_gap11", "t_gap11b"} {
		if turn := turnOf(t, gaps, id); turn.Status != appwire.TurnStatusCompleted || turn.CompletedAt != nil {
			t.Fatalf("gap turn %s = %s, want completed", id, dump(turn))
		}
	}
	session := indexedCandidates(t, newFormatFixture(t, "new format session"), -1)
	var prelude []appitempaging.TranscriptItemCandidate
	for _, c := range session {
		if c.TurnID == appwire.SystemPreludeTurnID && c.Position.Entry > 0 {
			prelude = append(prelude, c)
		}
	}
	if len(prelude) != 2 || prelude[0].Turn.Status != appwire.TurnStatusCompleted {
		t.Fatalf("prelude entries = %s, want two completed items", dump(prelude))
	}
}

func TestNoticesProjectInTheirTurns(t *testing.T) {
	candidates := indexedCandidates(t, newFormatFixture(t, "notices"), -1)
	kinds := map[appwire.ThreadItemEventKind]string{}
	for _, c := range candidates {
		kinds[c.Item.EventKind] = c.TurnID
	}
	for kind, turnID := range map[appwire.ThreadItemEventKind]string{
		appwire.ThreadItemEventKindToolRepair: "t_gap21", appwire.ThreadItemEventKindGoalEnded: "t_gap21",
		appwire.ThreadItemEventKindTurnLimit: "t_gap21", appwire.ThreadItemEventKindSkillActivated: "turn_m21",
	} {
		if kinds[kind] != turnID {
			t.Fatalf("notice %s in turn %q, want %q (all: %v)", kind, kinds[kind], turnID, kinds)
		}
	}
}

// TestReplayOverAnAwaitingEntryAheadRebuilds: a crash after an extension
// rewrote a turn's awaiting ASSISTANT entry in place, past what the meta
// counts, leaves a TOOL_RESULTS entry to replay against a later round. The
// index rebuilds rather than orphan the result.
func TestReplayOverAnAwaitingEntryAheadRebuilds(t *testing.T) {
	fx := fixture{header: everything().header, lines: []fixtureLine{
		entryLine(opens("turn_m30", schema.TurnSpanExecution, user("two rounds"))),
		entryLine(inTurn("turn_m30", assistant(call("a1", "read_file", `{}`)))),
		entryLine(inTurn("turn_m30", results(result("a1", "read_file", "first round")))),
		entryLine(inTurn("turn_m30", assistant(call("a2", "grep", `{}`)))),
		entryLine(inTurn("turn_m30", results(result("a2", "grep", "second round")))),
	}}
	path, lines := writeHeaderOnly(t, fx)
	dir := t.TempDir()
	appendBytes(t, path, joinLines(lines[:2]))
	x := openIndex(t, path, dir)
	saved, err := os.ReadFile(filepath.Join(liveBuild(t, dir), metaFile))
	if err != nil {
		t.Fatal(err)
	}
	appendBytes(t, path, joinLines(lines[2:]))
	catchUp(t, x)
	if err := x.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(liveBuild(t, dir), metaFile), saved, 0o600); err != nil {
		t.Fatal(err)
	}
	replayed := openIndex(t, path, dir)
	if replayed.rebuilds != 1 {
		t.Fatalf("builds = %d, want a rebuild for the result whose round the turn moved past", replayed.rebuilds)
	}
	assertAllWindows(t, replayed, path)
}

// Header-derived prelude items are keyed apptranscript-item-v2:prelude:header:<part>
// at {entry: 0, item: part}, with a stable nonzero version so an item a window
// budget elides settles and can be fetched. The header never changes, so the
// version never moves.
func TestHeaderPreludeItemsKeyAtTheHeader(t *testing.T) {
	candidates := indexedCandidates(t, newFormatFixture(t, "new format session"), -1)
	header := candidates[0]
	if header.Position != (appwire.ThreadItemPosition{Entry: 0, Item: 0}) || header.Item.TranscriptKey != "apptranscript-item-v2:prelude:header:0" || header.Item.Version != 1 {
		t.Fatalf("header prelude item = %s, want key apptranscript-item-v2:prelude:header:0 at entry 0, version 1", dump(header.Item))
	}
	if got := ItemKey("anything", appwire.ThreadItemPosition{Entry: 0, Item: 2}); got != "apptranscript-item-v2:prelude:header:2" {
		t.Fatalf("ItemKey at the header = %q", got)
	}
}

// The prelude's entries join the prelude turn: turn_system, completed, as
// written with TurnKind "prelude".
func TestPreludeEntriesJoinTheCompletedPreludeTurn(t *testing.T) {
	session := indexedCandidates(t, newFormatFixture(t, "new format session"), -1)
	var entries int
	for _, c := range session {
		if c.Position.Entry == 0 {
			continue
		}
		if c.Item.Text == "prelude environment" || c.Item.Text == "prelude notes" {
			entries++
			if c.TurnID != appwire.SystemPreludeTurnID || c.Turn.Status != appwire.TurnStatusCompleted {
				t.Fatalf("prelude entry item in turn %s (%s), want the completed %s", c.TurnID, c.Turn.Status, appwire.SystemPreludeTurnID)
			}
		}
	}
	if entries != 2 {
		t.Fatalf("found %d prelude entry items, want 2", entries)
	}
	line := []byte(`{"kind":"entry","seq":1,"turn":{"kind":"ENVIRONMENT","message":{"role":"user","content":[{"kind":"text","text":"env"}]},"format":1,"turn_id":"turn_system","turn_kind":"prelude"}}`)
	entry, err := transcript.DecodeEntry(line)
	if err != nil || entry.Turn.TurnKind != schema.TurnSpanPrelude {
		t.Fatalf("decode a written prelude entry = %+v, %v", entry.Turn.TurnKind, err)
	}
}

// A tool item carries the ordinal + 1 of the TOOL_RESULTS entry that
// completed it; its key and position stay the opener's.
func TestToolItemsCarryTheirCompletingEntry(t *testing.T) {
	candidates := indexedCandidates(t, newFormatFixture(t, "new format session"), -1)
	for _, c := range candidates {
		if c.Item.CallID == "f1" {
			// Ordinals: 3 assistant, 5 results.
			if c.Item.CompletedAtEntry != 6 || c.Position != (appwire.ThreadItemPosition{Entry: 4, Item: 3}) {
				t.Fatalf("call item = %s, want completedAtEntry 6 at the opener's position", dump(c.Item))
			}
			return
		}
	}
	t.Fatal("no call item")
}

// A call whose execution turn completed with no TOOL_RESULTS for it (a crash
// before results; resume records an interrupted completion) projects as
// interrupted: the completion contributes to the item, raising its version.
func TestCallWithoutResultsIsInterruptedAtCompletion(t *testing.T) {
	fx := newFormatFixture(t, "interrupted call")
	before := indexedCandidates(t, fx, len(fx.lines)-1)
	after := indexedCandidates(t, fx, -1)
	find := func(candidates []appitempaging.TranscriptItemCandidate) appwire.ThreadItem {
		for _, c := range candidates {
			if c.Item.CallID == "ic1" {
				return c.Item
			}
		}
		t.Fatal("no call item")
		return appwire.ThreadItem{}
	}
	if call := find(before); call.Status == appwire.TurnStatusInterrupted {
		t.Fatalf("call before the completion = %s, want not yet interrupted", dump(call))
	}
	call := find(after)
	completionVersion := uint64(len(fx.lines))
	if call.Status != appwire.TurnStatusInterrupted || call.Version != completionVersion || call.CompletedAtEntry != 0 {
		t.Fatalf("call after the completion = %s, want interrupted at version %d with no completing results", dump(call), completionVersion)
	}
	for _, c := range after {
		if c.Item.CallID == "ic2" && c.Item.Status == appwire.TurnStatusInterrupted {
			t.Fatalf("the call that got results = %s, want it completed", dump(c.Item))
		}
	}
}

// A reopened turn runs on from a process that died or a run that failed, so
// nothing will answer the calls it was awaiting. They read as interrupted in
// both reads, however many rounds follow and whatever a restore records about
// them, and the reopen raises the call's version so a client holding it as
// running takes the change.
func TestCallsAReopenedTurnWasAwaitingAreInterrupted(t *testing.T) {
	want := map[string]string{
		"rc1": appwire.TurnStatusInterrupted,
		"rc2": appwire.TurnStatusCompleted,
		"rc3": appwire.TurnStatusCompleted,
		"rc4": appwire.TurnStatusInterrupted,
		"rc5": appwire.TurnStatusCompleted,
		"rc6": appwire.TurnStatusInterrupted,
		"rc7": appwire.TurnStatusCompleted,
	}
	statuses := func(items []appwire.ThreadItem) map[string]string {
		got := map[string]string{}
		for _, item := range items {
			if item.CallID != "" {
				got[item.CallID] = item.Status
			}
		}
		return got
	}
	fx := newFormatFixture(t, "calls cut off before a reopen")
	var full []appwire.ThreadItem
	for _, turn := range fullReadTurns(t, fx) {
		full = append(full, turn.Items...)
	}
	if got := statuses(full); !reflect.DeepEqual(got, want) {
		t.Errorf("full read call statuses = %v, want %v", got, want)
	}
	var indexed []appwire.ThreadItem
	for _, candidate := range indexedCandidates(t, fx, -1) {
		indexed = append(indexed, candidate.Item)
	}
	if got := statuses(indexed); !reflect.DeepEqual(got, want) {
		t.Errorf("indexed call statuses = %v, want %v", got, want)
	}

	// The result recorded for a cut-off call is there to read in its row.
	for name, items := range map[string][]appwire.ThreadItem{"full": full, "indexed": indexed} {
		explained := slices.ContainsFunc(items, func(item appwire.ThreadItem) bool {
			return item.CallID == "rc6" && strings.Contains(item.Output+item.Error, "no output was recorded")
		})
		if !explained {
			t.Errorf("%s read does not carry the result recorded for the cut-off call", name)
		}
	}

	const reopened = 4 // lines up to and including turn_m24's reopen
	running := itemsOf(indexedCandidates(t, fx, reopened-1), "turn_m24")
	if got := statuses(running)["rc1"]; got == appwire.TurnStatusInterrupted {
		t.Fatalf("rc1 before the reopen = %s, want it still running", got)
	}
	for _, item := range itemsOf(indexedCandidates(t, fx, reopened), "turn_m24") {
		if item.CallID == "rc1" && (item.Status != appwire.TurnStatusInterrupted || item.Version != reopened) {
			t.Fatalf("rc1 at the reopen = %s, want interrupted at version %d", dump(item), reopened)
		}
	}
}

// A turn that ended, or that runs again, has nothing left to answer a call of
// an earlier round either: both reads show every call it left unanswered as
// interrupted, whatever rounds follow. A call announced after the reopen still
// runs.
func TestEveryCallARunLeftUnansweredIsInterruptedAtItsEnd(t *testing.T) {
	fx := newFormatFixture(t, "results lost before later rounds")
	want := map[string]string{
		"lc1": appwire.TurnStatusInterrupted,
		"lc2": appwire.TurnStatusCompleted,
		"lc3": appwire.TurnStatusCompleted,
		"lc4": appwire.TurnStatusInterrupted,
		"lc5": appwire.TurnStatusCompleted,
		"lc6": appwire.TurnStatusInProgress,
	}
	reads := map[string][]appwire.ThreadItem{}
	for _, turn := range fullReadTurns(t, fx) {
		reads["full"] = append(reads["full"], turn.Items...)
	}
	for _, candidate := range indexedCandidates(t, fx, -1) {
		reads["indexed"] = append(reads["indexed"], candidate.Item)
	}
	for name, items := range reads {
		got := map[string]string{}
		for _, item := range items {
			if item.CallID != "" {
				got[item.CallID] = item.Status
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s read call statuses = %v, want %v", name, got, want)
		}
	}
}

// A legacy call names no turn whose end would settle it. It runs until an entry
// after it shows that the session moved on, and a result recorded even later
// still completes it, in its own place and never as a row of its own.
func TestALegacyCallRunsUntilTheSessionMovesOn(t *testing.T) {
	const (
		running     = appwire.TurnStatusInProgress
		interrupted = appwire.TurnStatusInterrupted
		completed   = appwire.TurnStatusCompleted
	)
	for _, tc := range []struct {
		name    string
		fixture string
		entries int // of the fixture; negative for all
		want    map[string]string
	}{
		{"the last call", "legacy calls left unanswered", 2, map[string]string{"ll1": running}},
		{"a marker after it", "legacy calls left unanswered", 3, map[string]string{"ll1": running}},
		{"an input after it", "legacy calls left unanswered", 4, map[string]string{"ll1": interrupted}},
		{"a sibling with a result", "legacy calls left unanswered", 7, map[string]string{"ll1": interrupted, "ll2": interrupted, "ll3": completed}},
		{"a result after the next input", "legacy calls left unanswered", 8, map[string]string{"ll1": interrupted, "ll2": completed, "ll3": completed}},
		{"a result behind a marker", "legacy calls left unanswered", -1, map[string]string{"ll1": interrupted, "ll2": completed, "ll3": completed, "ll4": completed, "ll5": running}},
		{"a delivery after it", "legacy call cut off by a new format turn", 3, map[string]string{"lg2": running}},
		{"a turn of the new format after it", "legacy call cut off by a new format turn", -1, map[string]string{"lg2": interrupted}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFormatFixture(t, tc.fixture)
			if tc.entries >= 0 {
				fx.lines = fx.lines[:tc.entries]
			}
			reads := map[string][]appwire.ThreadItem{}
			for _, turn := range fullReadTurns(t, fx) {
				reads["full"] = append(reads["full"], turn.Items...)
			}
			for _, candidate := range indexedCandidates(t, fx, -1) {
				reads["indexed"] = append(reads["indexed"], candidate.Item)
			}
			for name, items := range reads {
				got := map[string]string{}
				for _, item := range items {
					if item.CallID == "" {
						continue
					}
					if _, twice := got[item.CallID]; twice {
						t.Errorf("%s read shows call %s in two rows: %s", name, item.CallID, dump(items))
					}
					got[item.CallID] = item.Status
					if item.Status == completed && (item.ArgumentsJSON == "" || item.Output == "") {
						t.Errorf("%s read shows call %s without its arguments or its result: %s", name, item.CallID, dump(item))
					}
				}
				if !reflect.DeepEqual(got, tc.want) {
					t.Errorf("%s read call statuses = %v, want %v", name, got, tc.want)
				}
			}
		})
	}
}

// fullReadTurnWant is the turn shape a full-read row checks on every
// fragment of the turn and on the index's matching turn.
type fullReadTurnWant struct {
	status          string
	wantErrorNil    bool
	wantErrorNonNil bool
	durationNil     bool
	checkDuration   bool
	duration        int64
	completedNil    bool
	checkCompleted  bool
	completedAt     int64
}

func (w fullReadTurnWant) check(t *testing.T, label string, turn appwire.Turn) {
	t.Helper()
	if turn.Status != w.status {
		t.Fatalf("%s = %s, want %s", label, dump(turn), w.status)
	}
	if w.wantErrorNil && turn.Error != nil {
		t.Fatalf("%s = %s, want no error", label, dump(turn))
	}
	if w.wantErrorNonNil && turn.Error == nil {
		t.Fatalf("%s = %s, want the file's diagnostic", label, dump(turn))
	}
	if w.durationNil && turn.DurationMS != nil {
		t.Fatalf("%s = %s, want no duration", label, dump(turn))
	}
	if w.checkDuration && (turn.DurationMS == nil || *turn.DurationMS != w.duration) {
		t.Fatalf("%s = %s, want duration %d ms", label, dump(turn), w.duration)
	}
	if w.completedNil && turn.CompletedAt != nil {
		t.Fatalf("%s = %s, want no completion time", label, dump(turn))
	}
	if w.checkCompleted && (turn.CompletedAt == nil || *turn.CompletedAt != w.completedAt) {
		t.Fatalf("%s = %s, want completion time %d", label, dump(turn), w.completedAt)
	}
}

func fullReadCallRows(turns []appwire.Turn, turnID string) []string {
	var rows []string
	for _, turn := range turns {
		if turn.ID != turnID {
			continue
		}
		for _, item := range turn.Items {
			if item.Type == "commandExecution" {
				rows = append(rows, item.CallID+"|"+item.Status)
			}
		}
	}
	return rows
}

func indexedCallRows(items []appwire.ThreadItem) []string {
	var rows []string
	for _, item := range items {
		if item.Type == "commandExecution" {
			rows = append(rows, item.CallID+"|"+item.Status)
		}
	}
	return rows
}

// TestFullReadTurns checks the full read against the index across the turn
// shapes a saved session can contain: completion and reopen folds, stamped
// figures, diagnostics, open executions, gap openers and unanswered calls.
func TestFullReadTurns(t *testing.T) {
	for _, tc := range []struct {
		name         string
		fixture      string
		entries      int // prefix length of the fixture lines; negative for all
		lines        []fixtureLine
		turnID       string
		minFragments int
		want         fullReadTurnWant
		checkCalls   func(t *testing.T, turns []appwire.Turn, indexed []appitempaging.TranscriptItemCandidate)
	}{
		{
			name: "interrupted completion folds into status", fixture: "interrupted call", entries: -1,
			turnID: "turn_m22", want: fullReadTurnWant{status: appwire.TurnStatusInterrupted},
		},
		{
			name: "reopen and completion fold in order", fixture: "open and reclaimed", entries: -1,
			turnID: "turn_m16", minFragments: 2,
			want: fullReadTurnWant{status: appwire.TurnStatusCompleted, wantErrorNil: true},
		},
		{
			name: "stamped completion figures on turn_m15", fixture: "open and reclaimed", entries: -1,
			turnID: "turn_m15",
			want: fullReadTurnWant{
				status: appwire.TurnStatusCompleted, wantErrorNil: true,
				checkDuration: true, duration: 5000,
				checkCompleted: true, completedAt: fixtureClock.Add(45e9).UnixMilli(),
			},
		},
		{
			name: "stamped completion figures on turn_m16", fixture: "open and reclaimed", entries: -1,
			turnID: "turn_m16",
			want: fullReadTurnWant{
				status: appwire.TurnStatusCompleted, wantErrorNil: true,
				checkDuration: true, duration: 2500,
				checkCompleted: true, completedAt: fixtureClock.Add(48e9).UnixMilli(),
			},
		},
		{
			name: "reopen clears completion figures", fixture: "open and reclaimed", entries: 10,
			turnID: "turn_m16",
			want:   fullReadTurnWant{status: appwire.TurnStatusInProgress, durationNil: true, completedNil: true},
		},
		{
			name: "zero duration is kept", fixture: "open and reclaimed",
			lines: []fixtureLine{
				entryLine(opens("turn_z1", schema.TurnSpanExecution, user("instant"))),
				entryLine(inTurn("turn_z1", assistant(text("done")))),
				entryLine(completion("turn_z1", schema.TurnCompleted, 5, 0)),
			},
			turnID: "turn_z1",
			want:   fullReadTurnWant{status: appwire.TurnStatusCompleted, checkDuration: true, duration: 0},
		},
		{
			name: "stamped failure diagnostic on every fragment", fixture: "delivery inside an execution",
			lines: []fixtureLine{
				entryLine(opens("turn_d1", schema.TurnSpanExecution, user("start"))),
				entryLine(inTurn("turn_d1", assistant(text("working")))),
				entryLine(opens("t_delivery_d1", schema.TurnSpanDelivery, steering("a note"))),
				entryLine(inTurn("turn_d1", standalone(schema.TurnFailure, "run failed"))),
				entryLine(completion("turn_d1", schema.TurnFailed, 20, 700)),
			},
			turnID: "turn_d1",
			want:   fullReadTurnWant{status: appwire.TurnStatusFailed, wantErrorNonNil: true},
		},
		{
			name: "reopened turn reports in progress", fixture: "open and reclaimed",
			lines: []fixtureLine{
				entryLine(opens("turn_r1", schema.TurnSpanExecution, user("start"))),
				entryLine(inTurn("turn_r1", assistant(text("working")))),
				entryLine(completion("turn_r1", schema.TurnFailed, 20, 700)),
				entryLine(reopen("turn_r1")),
			},
			turnID: "turn_r1", want: fullReadTurnWant{status: appwire.TurnStatusInProgress},
		},
		{
			name: "replayed failure copy is ignored", fixture: "open and reclaimed",
			lines: func() []fixtureLine {
				older := inTurn("turn_c1", standalone(schema.TurnFailure, "older failure"))
				return []fixtureLine{
					entryLine(opens("turn_c1", schema.TurnSpanExecution, user("start"))),
					entryLine(inTurn("turn_c1", assistant(text("working")))),
					entryLine(older),
					entryLine(inTurn("turn_c1", standalone(schema.TurnFailure, "latest failure"))),
					entryLine(completion("turn_c1", schema.TurnFailed, 20, 700)),
					entryLine(foldCopy(older, 2)),
				}
			}(),
			turnID: "turn_c1",
			want:   fullReadTurnWant{status: appwire.TurnStatusFailed},
			checkCalls: func(t *testing.T, turns []appwire.Turn, indexed []appitempaging.TranscriptItemCandidate) {
				indexedTurn := turnOf(t, indexed, "turn_c1")
				for i := range turns {
					if turns[i].ID != "turn_c1" {
						continue
					}
					if !reflect.DeepEqual(turns[i].Error, indexedTurn.Error) {
						t.Fatalf("full read turn_c1 fragment %d = %s, want the index's diagnostic %+v", i, dump(turns[i]), indexedTurn.Error)
					}
				}
			},
		},
		{
			name: "open execution stays in progress", fixture: "open and reclaimed", entries: 2,
			turnID: "turn_m15",
			want:   fullReadTurnWant{status: appwire.TurnStatusInProgress, durationNil: true, completedNil: true},
		},
		{
			name: "open execution ignores failure diagnostic", fixture: "open and reclaimed",
			lines: []fixtureLine{
				entryLine(opens("turn_f1", schema.TurnSpanExecution, user("start"))),
				entryLine(inTurn("turn_f1", assistant(text("working")))),
				entryLine(inTurn("turn_f1", standalone(schema.TurnFailure, "run failed"))),
			},
			turnID: "turn_f1",
			want:   fullReadTurnWant{status: appwire.TurnStatusInProgress, wantErrorNil: true},
		},
		{
			name: "gap opened by notice stays completed", fixture: "notices",
			lines: []fixtureLine{
				entryLine(opens("t_gap_n1", schema.TurnSpanGap, noticed(schema.NoticeInfo{Kind: schema.NoticeGoalEnded, GoalEnded: &schema.GoalEndedNotice{Status: "complete", Iterations: 2}}))),
				entryLine(inTurn("t_gap_n1", withModel(standalone(schema.TurnModelSwitch, "switched to gpt-next"), "gpt-next"))),
			},
			turnID: "t_gap_n1", want: fullReadTurnWant{status: appwire.TurnStatusCompleted},
		},
		{
			name: "unanswered calls interrupted at completion", fixture: "interrupted call", entries: -1,
			turnID: "turn_m22", want: fullReadTurnWant{status: appwire.TurnStatusInterrupted},
			checkCalls: func(t *testing.T, turns []appwire.Turn, indexed []appitempaging.TranscriptItemCandidate) {
				want := map[string]string{
					"ic1": appwire.TurnStatusInterrupted,
					"ic2": appwire.TurnStatusCompleted,
				}
				full := map[string]string{}
				for _, turn := range turns {
					for _, item := range turn.Items {
						if item.CallID != "" {
							full[item.CallID] = item.Status
						}
					}
				}
				if !reflect.DeepEqual(full, want) {
					t.Fatalf("full read call statuses = %v, want %v", full, want)
				}
				idx := map[string]string{}
				for _, item := range itemsOf(indexed, "turn_m22") {
					if item.CallID != "" {
						idx[item.CallID] = item.Status
					}
				}
				if !reflect.DeepEqual(idx, want) {
					t.Fatalf("indexed call statuses = %v, want %v", idx, want)
				}
			},
		},
		{
			name: "interrupted steering gap stays completed", fixture: "gap turns",
			lines: func() []fixtureLine {
				canceled := steering("cancelled before it began")
				canceled.SteeringKind = events.SteeringKindInterrupted
				return []fixtureLine{
					entryLine(opens("t_gap_c1", schema.TurnSpanGap, canceled)),
				}
			}(),
			turnID: "t_gap_c1", want: fullReadTurnWant{status: appwire.TurnStatusCompleted},
		},
		{
			name: "duplicated call id unanswered", fixture: "interrupted call",
			lines: []fixtureLine{
				entryLine(opens("turn_dup1", schema.TurnSpanExecution, user("start"))),
				entryLine(inTurn("turn_dup1", inRound(assistant(text("calling"), call("dup1", "read_file", `{}`), call("dup1", "read_file", `{}`)), "r_dup"))),
				entryLine(completion("turn_dup1", schema.TurnInterrupted, 90, 10)),
			},
			turnID: "turn_dup1", want: fullReadTurnWant{status: appwire.TurnStatusInterrupted},
			checkCalls: func(t *testing.T, turns []appwire.Turn, indexed []appitempaging.TranscriptItemCandidate) {
				want := []string{"dup1|" + appwire.TurnStatusInterrupted, "dup1|" + appwire.TurnStatusInterrupted}
				if got := fullReadCallRows(turns, "turn_dup1"); !reflect.DeepEqual(got, want) {
					t.Fatalf("full read call rows = %v, want %v", got, want)
				}
				if got := indexedCallRows(itemsOf(indexed, "turn_dup1")); !reflect.DeepEqual(got, want) {
					t.Fatalf("indexed call rows = %v, want %v", got, want)
				}
			},
		},
		{
			name: "duplicated call id answered", fixture: "interrupted call",
			lines: []fixtureLine{
				entryLine(opens("turn_dup1", schema.TurnSpanExecution, user("start"))),
				entryLine(inTurn("turn_dup1", inRound(assistant(text("calling"), call("dup1", "read_file", `{}`), call("dup1", "read_file", `{}`)), "r_dup"))),
				entryLine(inTurn("turn_dup1", results(result("dup1", "read_file", "ok")))),
				entryLine(completion("turn_dup1", schema.TurnCompleted, 91, 10)),
			},
			turnID: "turn_dup1", want: fullReadTurnWant{status: appwire.TurnStatusCompleted},
			checkCalls: func(t *testing.T, turns []appwire.Turn, indexed []appitempaging.TranscriptItemCandidate) {
				want := []string{"dup1|" + appwire.TurnStatusCompleted, "dup1|" + appwire.TurnStatusInterrupted}
				if got := fullReadCallRows(turns, "turn_dup1"); !reflect.DeepEqual(got, want) {
					t.Fatalf("full read call rows = %v, want %v", got, want)
				}
				if got := indexedCallRows(itemsOf(indexed, "turn_dup1")); !reflect.DeepEqual(got, want) {
					t.Fatalf("indexed call rows = %v, want %v", got, want)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFormatFixture(t, tc.fixture)
			if tc.lines != nil {
				fx.lines = tc.lines
			} else if tc.entries >= 0 {
				fx.lines = fx.lines[:tc.entries]
			}
			turns := fullReadTurns(t, fx)
			minFragments := tc.minFragments
			if minFragments == 0 {
				minFragments = 1
			}
			fragments := 0
			for i := range turns {
				if turns[i].ID != tc.turnID {
					continue
				}
				fragments++
				tc.want.check(t, fmt.Sprintf("full read %s fragment %d", tc.turnID, i), turns[i])
			}
			if fragments < minFragments {
				t.Fatalf("full read %s fragments = %d, want at least %d: %s", tc.turnID, fragments, minFragments, dump(turns))
			}
			indexed := indexedCandidates(t, fx, -1)
			tc.want.check(t, "indexed "+tc.turnID, turnOf(t, indexed, tc.turnID))
			if tc.checkCalls != nil {
				tc.checkCalls(t, turns, indexed)
			}
		})
	}
}

// fullReadTurns projects a fixture through the whole-file reader with one
// tool-call registry, the way the hub's past-turn merge projects a saved
// session.
func fullReadTurns(t testing.TB, fx fixture) []appwire.Turn {
	t.Helper()
	reg := apptranscript.NewToolCallRegistry()
	proj, err := apptranscript.ItemTurnProjectionFromFile(writeFixture(t, fx), transcript.DefaultMaxLineBytes, func(turn schema.Turn, turnID string, entryIndex int) []appwire.ThreadItem {
		items, _ := apptranscript.ProjectTurnParts(turnID, entryIndex, turn, reg, nil, nil)
		return items
	})
	if err != nil {
		t.Fatal(err)
	}
	return proj.Turns
}
