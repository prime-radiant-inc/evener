package hub

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// shellRound describes one assistant round in a seeded transcript: a shell call
// and its result — the exit code the result carries, and whether the result
// itself errored. A nonzero exit ALONE is not a failure (Jesse, 2026-10-16), so
// the count moves only on isError.
type shellRound struct {
	exitCode int64
	isError  bool
}

// seedPastSessionWithShellExits writes a real transcript of shell calls with
// the given exit codes, plus a meta. divergenceTurn > 0 makes it a fork child
// whose entries before that ordinal are the inherited parent prefix.
//
// The id is minted rather than passed in: PastIndex.Rebuild silently drops any
// session whose id fails identifier.ValidateSessionID.
func seedPastSessionWithShellExits(t testing.TB, divergenceTurn int, rounds []shellRound) (hubcore.WebConfig, hubcore.PastEntry) {
	t.Helper()
	sessionID := identifier.MustNewSessionID()
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-failures-0000000000")
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0).UTC()
	meta := schema.SessionMeta{
		ID: sessionID, ProfileID: "anthropic", Model: "claude-opus-4-5",
		CreatedAt: now, UpdatedAt: now, TurnCount: len(rounds) * 2,
		EnvInfo:        schema.EnvironmentInfo{WorkingDir: "/tmp/project"},
		DivergenceTurn: divergenceTurn,
	}
	if divergenceTurn > 0 {
		meta.ParentSessionID = identifier.MustNewSessionID()
	}
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	w, err := transcript.NewWriter(filepath.Join(stateDir, "sessions", sessionID+".transcript.jsonl"), transcript.Header{
		SessionID: sessionID, CreatedAt: now, ProfileID: "anthropic", Model: "claude-opus-4-5",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Fixture, not a durability test: batch the writes so seeding does not pay
	// one fsync per Append.
	w.SyncInterval = time.Hour
	for i, round := range rounds {
		id := "call_" + string(rune('a'+i%26))
		state, err := json.Marshal(map[string]any{"exit_code": round.exitCode})
		if err != nil {
			t.Fatal(err)
		}
		announce := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
			Kind:     llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{ID: id, Name: "shell", Arguments: json.RawMessage(`{"command":"go test ./..."}`)},
		}}}
		results := llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{
			Kind:       llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{ToolCallID: id, Name: "shell", Content: "output", ToolState: state, IsError: round.isError},
		}}}
		if _, err := w.Record(schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("run it")}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Record(schema.Turn{Kind: schema.TurnAssistant, Message: announce}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Record(schema.Turn{Kind: schema.TurnToolResults, Message: results}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	indexPastTranscriptForTest(t, stateDir, sessionID)
	idx := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	entry, ok := idx.Find(sessionID)
	if !ok {
		t.Fatalf("past index did not find seeded session %s", sessionID)
	}
	return hubcore.WebConfig{Past: idx}, entry
}

// THE KATA (hw2n). A reader could not tell whether a session contained a
// failure without scrolling all of it. The read path now reports the count the
// session's own chrome can state.
func TestPastThreadRead_ReportsTheFailedToolCallCountFromTheFullTranscript(t *testing.T) {
	// Two nonzero exits alone (not failures) and one errored result (a failure):
	// the count is the errored one, never the exit codes.
	cfg, entry := seedPastSessionWithShellExits(t, 0, []shellRound{{exitCode: 0}, {exitCode: 1}, {isError: true}, {exitCode: 127}, {exitCode: 0}})

	thread := readSeededThread(t, cfg, entry)

	if thread.Evener.FailedToolCalls == nil {
		t.Fatal("thread.Evener.FailedToolCalls = nil, want the full-transcript count")
	}
	if got := *thread.Evener.FailedToolCalls; got != 1 {
		t.Fatalf("thread.Evener.FailedToolCalls = %d, want 1 (the errored result, not the two exit codes)", got)
	}
}

// A clean session reports a REAL zero, not an absence. The distinction is the
// whole reason the field is a pointer: the client renders zero as nothing, but
// a future surface that wants to say "nothing failed" must be able to tell
// "measured, none" from "nobody counted".
func TestPastThreadRead_ReportsZeroForASessionWhereNothingFailed(t *testing.T) {
	cfg, entry := seedPastSessionWithShellExits(t, 0, []shellRound{{exitCode: 0}, {exitCode: 0}, {exitCode: 0}})

	thread := readSeededThread(t, cfg, entry)

	if thread.Evener.FailedToolCalls == nil {
		t.Fatal("thread.Evener.FailedToolCalls = nil, want a measured 0 for a clean session")
	}
	if got := *thread.Evener.FailedToolCalls; got != 0 {
		t.Fatalf("thread.Evener.FailedToolCalls = %d, want 0", got)
	}
}

// A fork child's transcript opens with a verbatim copy of the parent's prefix.
// Those failures were the parent's; attributing them to the child is the same
// bug DivergenceTurn already prevents for tokens.
func TestPastThreadRead_ForkFailureCountExcludesTheInheritedParentPrefix(t *testing.T) {
	// Rounds 1-2 (entries 1-6: user+announce+results each) are the parent's;
	// the child's own history starts at entry 7.
	cfg, entry := seedPastSessionWithShellExits(t, 7, []shellRound{{isError: true}, {isError: true}, {isError: true}})

	thread := readSeededThread(t, cfg, entry)

	if thread.Evener.FailedToolCalls == nil {
		t.Fatal("thread.Evener.FailedToolCalls = nil, want the child's own count")
	}
	if got := *thread.Evener.FailedToolCalls; got != 1 {
		t.Fatalf("thread.Evener.FailedToolCalls = %d, want 1 (the parent's two failures are not the child's)", got)
	}
}

// A legacy format_version 1 transcript is unreadable, so the count is UNKNOWN
// and stays absent — and the rest of the thread still projects. Reporting a
// comforting 0 for a session nobody can read is the exact misreading this
// count exists to prevent.
func TestPastThreadRead_LegacyTranscriptLeavesTheFailureCountAbsent(t *testing.T) {
	cfg, entry := seedPastSessionWithShellExits(t, 0, []shellRound{{isError: true}})
	path := filepath.Join(entry.StateDir, "sessions", entry.Row().ID+".transcript.jsonl")
	if err := os.WriteFile(path, []byte(`{"kind":"header","format_version":1}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	thread := readSeededThread(t, cfg, entry)

	if thread.Evener.FailedToolCalls != nil {
		t.Fatalf("thread.Evener.FailedToolCalls = %d, want absent for an unreadable transcript", *thread.Evener.FailedToolCalls)
	}
	if thread.ID != entry.Row().ID {
		t.Fatalf("thread.ID = %q, want the rest of the projection intact", thread.ID)
	}
}

func TestPastThreadRead_MissingTranscriptLeavesTheFailureCountAbsent(t *testing.T) {
	cfg, entry := seedPastSessionWithShellExits(t, 0, []shellRound{{isError: true}})
	if err := os.Remove(filepath.Join(entry.StateDir, "sessions", entry.Row().ID+".transcript.jsonl")); err != nil {
		t.Fatal(err)
	}

	thread := readSeededThread(t, cfg, entry)

	if thread.Evener.FailedToolCalls != nil {
		t.Fatalf("thread.Evener.FailedToolCalls = %d, want absent when the transcript is gone", *thread.Evener.FailedToolCalls)
	}
}

// THE POINT of doing this server-side. Only ~47% of a long session's document
// hydrates at load (kata hw2n), so a count over the loaded window undercounts.
// The derived count must not move with the window thread/read returns.
func TestPastThreadRead_FailureCountIsIndependentOfTheTurnWindow(t *testing.T) {
	cfg, entry := seedPastSessionWithShellExits(t, 0, []shellRound{{exitCode: 1}, {isError: true}, {exitCode: 1}, {isError: true}, {exitCode: 1}})

	resp, ok := requirePastThreadReadResponse(t, cfg, appwire.ThreadReadParams{
		Ref: "local:" + entry.Row().ID, IncludeTurns: true, ItemLimit: 1,
	})
	if !ok {
		t.Fatalf("past thread %s not found", entry.Row().ID)
	}

	if resp.OlderCursor == "" {
		t.Fatal("OlderCursor is empty; the fixture must actually truncate for this test to mean anything")
	}
	if resp.Thread.Evener.FailedToolCalls == nil {
		t.Fatal("thread.Evener.FailedToolCalls = nil on a windowed read, want the full-transcript count")
	}
	if got := *resp.Thread.Evener.FailedToolCalls; got != 2 {
		t.Fatalf("windowed read reported %d failures, want 2 (the whole transcript's errored results, not the window's)", got)
	}
}

// The thread-list and transcript-target sweeps run this projector once per
// session in the state dir. A transcript scan per entry there costs a read of
// every transcript on disk (measured at 1.09s over 1592 files in kata 5tdg),
// so the sweep path must stay off it and report absent instead.
func TestPastEntryThread_DoesNotDeriveTheFailureCountOnTheListSweepPath(t *testing.T) {
	cfg, entry := seedPastSessionWithShellExits(t, 0, []shellRound{{isError: true}, {isError: true}})

	thread, err := pastEntryThread(context.Background(), cfg, entry, pastThreadMeta(t, entry), false)
	if err != nil {
		t.Fatalf("pastEntryThread: %v", err)
	}

	if thread.Evener.FailedToolCalls != nil {
		t.Fatalf("sweep projector reported %d failures; it must not scan transcripts", *thread.Evener.FailedToolCalls)
	}
}

func TestPastThreadListDoesNotDiscoverSkills(t *testing.T) {
	cfg, entry := seedPastSessionWithSkillFixtures(t)
	var calls int
	previous := discoverPastThreadSkillCatalog
	discoverPastThreadSkillCatalog = func(schema.SessionMeta) pastThreadSkillCatalog {
		calls++
		return pastThreadSkillCatalog{Skills: []appwire.EvenerSkillInfo{{Name: "unexpected"}}}
	}
	t.Cleanup(func() { discoverPastThreadSkillCatalog = previous })

	if _, err := pastEntryThread(context.Background(), cfg, entry, pastThreadMeta(t, entry), false); err != nil {
		t.Fatal(err)
	}
	sources := appsource.NewRegistry()
	live := appwire.Thread{ID: "live", SessionID: "live", Source: "fixture", Evener: appwire.EvenerThread{Ref: "fixture:live"}}
	sources.Add(&listThreadSource{id: "fixture", thread: live, relayLifecycleSource: relayLifecycleSource{thread: live}})
	if _, err := hubThreadList(context.Background(), cfg, sources, appwire.ThreadListParams{}); err != nil {
		t.Fatal(err)
	}
	if _, err := hubThreadTranscriptList(context.Background(), cfg, sources, appwire.ThreadTranscriptListParams{Ref: "fixture:live"}); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("thread/navigation sweep made %d cold skill-discovery calls, want 0", calls)
	}
}

func TestPastThreadTurnsListDoesNotDiscoverSkills(t *testing.T) {
	cfg, entry := seedPastSessionWithSkillFixtures(t)
	var calls int
	previous := discoverPastThreadSkillCatalog
	discoverPastThreadSkillCatalog = func(schema.SessionMeta) pastThreadSkillCatalog {
		calls++
		return pastThreadSkillCatalog{Skills: []appwire.EvenerSkillInfo{{Name: "unexpected"}}}
	}
	t.Cleanup(func() { discoverPastThreadSkillCatalog = previous })

	_, ok, err := pastThreadTurnsList(context.Background(), cfg, appwire.ThreadTurnsListParams{Ref: "local:" + entry.Row().ID, ItemLimit: 1})
	if err != nil || !ok {
		t.Fatalf("pastThreadTurnsList = %v, %v", err, ok)
	}
	if calls != 0 {
		t.Fatalf("turn-page sweep made %d cold skill-discovery calls, want 0", calls)
	}
}

func TestMergePastThreadForReadKeepsLiveDiagnostics(t *testing.T) {
	cfg, entry := seedPastSessionWithSkillFixtures(t)
	var calls int
	previous := discoverPastThreadSkillCatalog
	discoverPastThreadSkillCatalog = func(schema.SessionMeta) pastThreadSkillCatalog {
		calls++
		return pastThreadSkillCatalog{Skills: []appwire.EvenerSkillInfo{{Name: "unexpected"}}}
	}
	t.Cleanup(func() { discoverPastThreadSkillCatalog = previous })
	liveDiagnostics := &appwire.EvenerDiagnostics{Tools: []appwire.EvenerToolInfo{{Name: "live-tool"}}}
	got, err := mergePastThreadForRead(context.Background(), cfg, appwire.ThreadReadParams{Ref: "local:" + entry.Row().ID}, appwire.Thread{
		ID: entry.Row().ID, SessionID: entry.Row().ID, Evener: appwire.EvenerThread{Diagnostics: liveDiagnostics},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.Evener.Diagnostics != liveDiagnostics || len(got.Evener.Diagnostics.Skills) != 0 || len(got.Evener.Diagnostics.Tools) != 1 {
		t.Fatalf("live diagnostics were replaced or changed: %+v", got.Evener.Diagnostics)
	}
	if calls != 0 {
		t.Fatalf("live diagnostics caused %d discarded discovery calls, want 0", calls)
	}
}

func TestMergePastThreadForReadUsesPastDiagnosticsWhenLiveAbsent(t *testing.T) {
	cfg, entry := seedPastSessionWithSkillFixtures(t)
	got, err := mergePastThreadForRead(context.Background(), cfg, appwire.ThreadReadParams{Ref: "local:" + entry.Row().ID}, appwire.Thread{
		ID: entry.Row().ID, SessionID: entry.Row().ID,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.Evener.Diagnostics == nil || !hasSkill(got.Evener.Diagnostics.Skills, "project-skill") {
		t.Fatalf("past diagnostics were not copied: %+v", got.Evener.Diagnostics)
	}
}
