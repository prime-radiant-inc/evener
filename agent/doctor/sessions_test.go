package doctor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/filecheck"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

// writeSessionsFixtureSession writes one session's transcript (with a real
// header and entries), meta, and jobs.jsonl, then stamps the transcript
// file's mtime — the signal ListSessions reads as "last activity" — to a
// caller-chosen time so --since filtering and ordering are deterministic
// without depending on wall-clock timing during the test run.
func writeSessionsFixtureSession(t testing.TB, bucketDir, sid string, header transcript.Header, turns []schema.Turn, meta schema.SessionMeta, jobsEvents []jobstore.Event, mtime time.Time) {
	t.Helper()
	path := filepath.Join(bucketDir, "sessions", sid+".transcript.jsonl")
	header.SessionID = sid
	w, err := transcript.NewWriterNoSync(path, header)
	if err != nil {
		t.Fatal(err)
	}
	w.SyncInterval = time.Hour
	for _, turn := range turns {
		if _, err := w.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}

	meta.ID = sid
	if err := schema.SaveSessionMeta(bucketDir, meta); err != nil {
		t.Fatal(err)
	}

	// writeJobsEvents' underlying jobstore.OpenNoSync does not create the
	// per-session subdir, so always lay down the (possibly empty) jobs.jsonl
	// first — mirroring writeSession's convention — before appending events.
	jobsPath := filepath.Join(bucketDir, "sessions", sid, "jobs.jsonl")
	writeFile(t, jobsPath, "")
	if len(jobsEvents) > 0 {
		writeJobsEvents(t, jobsPath, jobsEvents)
	}
}

// communicateCall builds a schema-valid communicate tool call: end_turn plus
// the full output envelope DefCommunicateNamed requires (message, data,
// artifacts) — additionalProperties:false at both the top level and inside
// output means no other shape is one the runtime could ever have produced.
// decision, when non-empty, is nested at output.decision — the shape
// provider.WithAllowedDecisions actually injects (addDecisionToSchema mutates
// output.properties, not the top-level schema).
func communicateCall(endTurn bool, decision string) llm.ContentPart {
	output := map[string]any{"message": "done", "data": map[string]any{}, "artifacts": []string{}}
	if decision != "" {
		output["decision"] = decision
	}
	args, err := json.Marshal(map[string]any{
		"message":  "done",
		"end_turn": endTurn,
		"output":   output,
	})
	if err != nil {
		panic(err)
	}
	return toolCall("communicate", string(args))
}

// sessionsFixture builds three sessions in one bucket:
//   - root: recent last activity, delegates to child, has one observer, ends
//     with a communicate(end_turn=true, output.decision="approve") call — the
//     outcome hint.
//   - child (subagent): recent last activity (slightly after root's, for
//     ordering), spawned by root (transcript header ParentSessionID),
//     meta.IsSubagent=true, last ASSISTANT turn has no result-tool call —
//     outcome hint "none".
//   - old: old last activity, outside any reasonable --since window.
//
// Returns base and the session ids, so tests can assert on specific rows.
func sessionsFixture(t *testing.T) (base, root, child, oldSID string) {
	t.Helper()
	base = t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	root = newSessionsTestSID(t)
	child = newSessionsTestSID(t)
	oldSID = newSessionsTestSID(t)
	observer := newSessionsTestSID(t)

	now := time.Now()
	recent := now.Add(-1 * time.Hour)
	old := now.Add(-1000 * time.Hour)

	// root: delegates to the child, observed by one observer, ends its last
	// assistant turn with a communicate(end_turn=true, output.decision) call.
	writeSessionsFixtureSession(t, bucket, root,
		transcript.Header{CreatedAt: now.Add(-2 * time.Hour), Model: "anthropic/claude-a"},
		[]schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("go")}}),
			schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
				communicateCall(true, "approve"),
			}}),
		},
		schema.SessionMeta{Model: "anthropic/claude-a", TurnCount: 2, ObservedBy: []string{observer}},
		nil,
		recent,
	)
	writeDelegateEvents(t, filepath.Join(bucket, "sessions", root, "delegates.jsonl"), []delegatestore.Event{
		{Kind: delegatestore.EventDelegateCreated, DelegateID: "del1", Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
			ChildSessionID:   child,
			TranscriptRef:    "proj:" + hash1 + ":" + child,
			OwnerSessionID:   root,
			VisibleSessionID: root,
			Task:             "explore fixture",
			AgentType:        "explorer",
			ToolNameCeiling:  []string{"communicate"},
			Resumable:        true,
		}}},
	})

	// child: subagent spawned by root; last assistant turn has a plain text
	// reply, no communicate call, so the outcome hint is "none".
	writeSessionsFixtureSession(t, bucket, child,
		transcript.Header{CreatedAt: now.Add(-90 * time.Minute), Model: "anthropic/claude-a", ParentSessionID: root},
		[]schema.Turn{
			schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{assistantText("still working")}}),
		},
		schema.SessionMeta{Model: "anthropic/claude-a", TurnCount: 1, IsSubagent: true},
		nil,
		recent.Add(1*time.Minute), // slightly more recent than root, for ordering
	)

	// oldSID: outside the --since window.
	writeSessionsFixtureSession(t, bucket, oldSID,
		transcript.Header{CreatedAt: old, Model: "anthropic/claude-a"},
		[]schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("ancient")}}),
		},
		schema.SessionMeta{Model: "anthropic/claude-a", TurnCount: 1},
		nil,
		old,
	)

	return base, root, child, oldSID
}

// Not parallel: rows share one fixture built once.
func TestListSessions_Report(t *testing.T) {
	base, root, child, oldSID := sessionsFixture(t)
	res, err := ListSessions(context.Background(), base, SessionsOpts{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		check func(t *testing.T)
	}{
		{
			name: "enumerates all by default",
			check: func(t *testing.T) {
				if len(res.Sessions) != 3 {
					t.Fatalf("sessions = %d, want 3 (no --since filter): %+v", len(res.Sessions), res.Sessions)
				}
				if len(res.Unreadable) != 0 {
					t.Fatalf("unreadable = %+v, want none", res.Unreadable)
				}
			},
		},
		{
			name: "sorts by last activity descending",
			check: func(t *testing.T) {
				rows := res.Sessions
				if len(rows) < 2 {
					t.Fatalf("need at least 2 rows to check order, got %d", len(rows))
				}
				if rows[0].SessionID != child {
					t.Errorf("rows[0] = %s, want %s (most recent last-activity first)", rows[0].SessionID, child)
				}
				for i := 1; i < len(rows); i++ {
					if rows[i-1].LastActivity.Before(rows[i].LastActivity) {
						t.Errorf("rows not sorted by last activity descending: row %d (%s, %s) before row %d (%s, %s)",
							i-1, rows[i-1].SessionID, rows[i-1].LastActivity, i, rows[i].SessionID, rows[i].LastActivity)
					}
				}
			},
		},
		{
			name: "parent linkage and subagent flag",
			check: func(t *testing.T) {
				var childRow *SessionRow
				for i := range res.Sessions {
					if res.Sessions[i].SessionID == child {
						childRow = &res.Sessions[i]
					}
				}
				if childRow == nil {
					t.Fatalf("child session %s missing from rows: %+v", child, res.Sessions)
				}
				if !childRow.IsSubagent {
					t.Error("child.IsSubagent = false, want true")
				}
				if childRow.ParentSessionID != root {
					t.Errorf("child.ParentSessionID = %q, want %q", childRow.ParentSessionID, root)
				}
			},
		},
		{
			name: "outcome hint",
			check: func(t *testing.T) {
				byID := map[string]SessionRow{}
				for _, r := range res.Sessions {
					byID[r.SessionID] = r
				}
				if got := byID[root].Outcome; got != "end_turn=true decision=approve" {
					t.Errorf("root outcome = %q, want end_turn=true decision=approve", got)
				}
				if got := byID[child].Outcome; got != "none" {
					t.Errorf("child outcome = %q, want none (last assistant turn has no result-tool call)", got)
				}
			},
		},
		{
			name: "delegate and observer counts",
			check: func(t *testing.T) {
				var rootRow SessionRow
				for _, r := range res.Sessions {
					if r.SessionID == root {
						rootRow = r
					}
				}
				if rootRow.DelegateCount != 1 {
					t.Errorf("root DelegateCount = %d, want 1", rootRow.DelegateCount)
				}
				if rootRow.ObserverCount != 1 {
					t.Errorf("root ObserverCount = %d, want 1", rootRow.ObserverCount)
				}
			},
		},
		{
			name: "transcript bytes",
			check: func(t *testing.T) {
				for _, r := range res.Sessions {
					if r.TranscriptBytes <= 0 {
						t.Errorf("session %s TranscriptBytes = %d, want > 0", r.SessionID, r.TranscriptBytes)
					}
				}
			},
		},
		{
			name: "human table",
			check: func(t *testing.T) {
				out := RenderSessions(res)
				for _, want := range []string{root, child, oldSID, "sessions=3"} {
					if !strings.Contains(out, want) {
						t.Errorf("rendered table missing %q:\n%s", want, out)
					}
				}
			},
		},
		{
			// TestListSessions_JSONFields is a smoke test that SessionsResult's JSON shape
			// is stable and carries the fields a batch study script would parse.
			name: "JSON fields",
			check: func(t *testing.T) {
				b, err := json.Marshal(res)
				if err != nil {
					t.Fatal(err)
				}
				var m map[string]any
				if err := json.Unmarshal(b, &m); err != nil {
					t.Fatal(err)
				}
				for _, key := range []string{"sessions", "unreadable"} {
					if _, ok := m[key]; !ok {
						t.Errorf("SessionsResult JSON missing field %q: %s", key, string(b))
					}
				}
				sessions, _ := m["sessions"].([]any)
				if len(sessions) == 0 {
					t.Fatalf("no sessions in JSON: %s", string(b))
				}
				row, _ := sessions[0].(map[string]any)
				for _, key := range []string{"session_id", "bucket", "started_at", "last_activity", "models", "turn_count", "transcript_bytes", "is_subagent", "delegate_count", "observer_count", "outcome"} {
					if _, ok := row[key]; !ok {
						t.Errorf("SessionRow JSON missing field %q: %s", key, string(b))
					}
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.check(t)
		})
	}
}

func TestListSessions_SinceFiltersOldSessions(t *testing.T) {
	base, _, _, oldSID := sessionsFixture(t)
	res, err := ListSessions(context.Background(), base, SessionsOpts{Since: 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Sessions) != 2 {
		t.Fatalf("sessions = %d, want 2 (oldSID is outside the 24h window): %+v", len(res.Sessions), res.Sessions)
	}
	for _, r := range res.Sessions {
		if r.SessionID == oldSID {
			t.Errorf("oldSID should have been filtered by --since 24h, got it in rows: %+v", r)
		}
	}
}

// TestListSessions_OutcomeHint_TopLevelStatusIsNotDecision guards against
// regressing to reading a schema-invalid top-level "status" field: no
// schema-valid communicate call can carry one (DefCommunicateNamed sets
// additionalProperties:false at the top level), so a call that only has one
// must report the same as a call with no decision at all.
func TestListSessions_OutcomeHint_TopLevelStatusIsNotDecision(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid := newSessionsTestSID(t)
	writeSessionsFixtureSession(t, bucket, sid,
		transcript.Header{CreatedAt: time.Now(), Model: "m"},
		[]schema.Turn{
			schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
				toolCall("communicate", `{"message":"done","end_turn":true,"status":"success"}`),
			}}),
		},
		schema.SessionMeta{Model: "m", TurnCount: 1},
		nil,
		time.Now(),
	)
	res, err := ListSessions(context.Background(), base, SessionsOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Sessions) != 1 {
		t.Fatalf("sessions = %d, want 1", len(res.Sessions))
	}
	if got := res.Sessions[0].Outcome; got != "end_turn=true" {
		t.Errorf("outcome = %q, want end_turn=true (a top-level status field is not schema-valid and must not surface)", got)
	}
}

func TestListSessions_OutcomeHint_SkipsCompactionFoldCopies(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid := newSessionsTestSID(t)
	earlierAssistant := schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		toolCall("read_file", `{"path":"a"}`),
	}})
	finalAssistant := schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		communicateCall(true, ""),
	}})
	writeSessionsFixtureSession(t, bucket, sid,
		transcript.Header{CreatedAt: time.Now(), Model: "m"},
		[]schema.Turn{
			earlierAssistant,
			finalAssistant,
			schema.NewTurn(schema.TurnCheckpoint, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("checkpoint")}}),
			foldCopy(earlierAssistant, 0),
		},
		schema.SessionMeta{TurnCount: 2},
		nil,
		time.Now(),
	)
	res, err := ListSessions(context.Background(), base, SessionsOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Sessions) != 1 {
		t.Fatalf("sessions = %d, want 1", len(res.Sessions))
	}
	if got := res.Sessions[0].Outcome; got != "end_turn=true" {
		t.Errorf("outcome = %q, want end_turn=true", got)
	}
}

func TestListSessions_ModelsFromHeaderAndMeta(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeSessionsFixtureSession(t, bucket, sidA,
		transcript.Header{CreatedAt: time.Now(), Model: "anthropic/claude-old"},
		nil,
		schema.SessionMeta{Model: "anthropic/claude-new", TurnCount: 0},
		nil,
		time.Now(),
	)
	res, err := ListSessions(context.Background(), base, SessionsOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Sessions) != 1 {
		t.Fatalf("sessions = %d, want 1", len(res.Sessions))
	}
	want := []string{"anthropic/claude-old", "anthropic/claude-new"}
	if len(res.Sessions[0].Models) != 2 || res.Sessions[0].Models[0] != want[0] || res.Sessions[0].Models[1] != want[1] {
		t.Errorf("Models = %v, want %v (header start model, then meta's current model — the mid-session switch trace)", res.Sessions[0].Models, want)
	}
}

func TestListSessions_BucketFilter(t *testing.T) {
	base := t.TempDir()
	bucketA := stateHomeBucket(base, hash1)
	bucketB := stateHomeBucket(base, hash2)
	now := time.Now()
	writeSessionsFixtureSession(t, bucketA, sidA, transcript.Header{CreatedAt: now, Model: "m"}, nil, schema.SessionMeta{Model: "m"}, nil, now)
	writeSessionsFixtureSession(t, bucketB, sidB, transcript.Header{CreatedAt: now, Model: "m"}, nil, schema.SessionMeta{Model: "m"}, nil, now)

	res, err := ListSessions(context.Background(), base, SessionsOpts{Bucket: hash1})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Sessions) != 1 || res.Sessions[0].SessionID != sidA {
		t.Fatalf("--bucket %s sessions = %+v, want just sidA", hash1, res.Sessions)
	}
}

// TestListSessions_UnreadableSessionIsListedNotFatal verifies that one corrupt
// session does not abort the whole sweep. It's listed
// in Unreadable, by name, with its error — and every other session in the
// same bucket still comes back in Sessions.
func TestListSessions_UnreadableSessionIsListedNotFatal(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)

	// A healthy sibling session that must survive the corrupt one.
	writeSessionsFixtureSession(t, bucket, sidB,
		transcript.Header{CreatedAt: time.Now(), Model: "m"}, nil, schema.SessionMeta{Model: "m", TurnCount: 0}, nil, time.Now())

	// The corrupt session: an unparseable transcript.
	path := filepath.Join(bucket, "sessions", sidA+".transcript.jsonl")
	writeFile(t, path, "not valid json\n")
	if err := schema.SaveSessionMeta(bucket, schema.SessionMeta{ID: sidA}); err != nil {
		t.Fatal(err)
	}

	res, err := ListSessions(context.Background(), base, SessionsOpts{})
	if err != nil {
		t.Fatalf("ListSessions should not fail the whole sweep on one corrupt session, got: %v", err)
	}
	if len(res.Sessions) != 1 || res.Sessions[0].SessionID != sidB {
		t.Fatalf("sidB should still be enumerated despite sidA's corruption, got sessions: %+v", res.Sessions)
	}
	if len(res.Unreadable) != 1 {
		t.Fatalf("unreadable = %d, want 1: %+v", len(res.Unreadable), res.Unreadable)
	}
	u := res.Unreadable[0]
	if u.SessionID != sidA {
		t.Errorf("unreadable session id = %q, want %q", u.SessionID, sidA)
	}
	if u.Error == "" {
		t.Error("unreadable entry should carry a non-empty error")
	}
	if !strings.Contains(u.Error, sidA) && !strings.Contains(u.Error, path) {
		t.Errorf("unreadable error should name the file/session, got: %v", u.Error)
	}
}

func TestRenderSessions_ListsUnreadable(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	path := filepath.Join(bucket, "sessions", sidA+".transcript.jsonl")
	writeFile(t, path, "not valid json\n")
	if err := schema.SaveSessionMeta(bucket, schema.SessionMeta{ID: sidA}); err != nil {
		t.Fatal(err)
	}
	res, err := ListSessions(context.Background(), base, SessionsOpts{})
	if err != nil {
		t.Fatal(err)
	}
	out := RenderSessions(res)
	if !strings.Contains(out, sidA) || !strings.Contains(out, "could not be read") {
		t.Errorf("rendered table should list the unreadable session:\n%s", out)
	}
}

// TestRenderSessions_TimesRenderedInUTC verifies that StartedAt
// (doc.Header.CreatedAt) and LastActivity (a file mtime, which
// time.Stat returns local-zoned on most platforms) come from different
// clocks -- RenderSessions must normalize both to UTC rather than mixing
// zones across the two time columns.
func TestRenderSessions_TimesRenderedInUTC(t *testing.T) {
	loc := time.FixedZone("UTC-7", -7*60*60)
	started := time.Date(2026, 8, 5, 10, 0, 0, 0, time.UTC)
	lastActivity := time.Date(2026, 8, 5, 5, 0, 0, 0, loc) // == 12:00:00Z
	res := SessionsResult{Sessions: []SessionRow{{
		SessionID: sidA, StartedAt: started, LastActivity: lastActivity,
	}}}
	out := RenderSessions(res)
	if !strings.Contains(out, "2026-08-05T10:00:00Z") {
		t.Errorf("started column not rendered in UTC:\n%s", out)
	}
	if !strings.Contains(out, "2026-08-05T12:00:00Z") {
		t.Errorf("last_activity column not rendered in UTC:\n%s", out)
	}
	if strings.Contains(out, "-07:00") {
		t.Errorf("last_activity column still carries a non-UTC offset:\n%s", out)
	}
}

// hashTree fingerprints every path and byte under root, so a read-only
// enumeration can prove it left the state tree byte-identical.
func hashTree(t testing.TB, root string) string {
	t.Helper()
	h := sha256.New()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		h.Write([]byte(rel))
		h.Write([]byte{0})
		if d.IsDir() {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		h.Write(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// TestListSessions_CorruptMetaListedAsUnreadable verifies that a session
// whose .meta.json is present but unparseable appears in Unreadable with a
// non-nil error rather than vanishing from the enumeration. The forensic
// contract (see UnreadableSession) is that every primary identity is
// reported readable or unreadable exactly once, and the read-only sweep
// must not mutate the tree.
func TestListSessions_CorruptMetaListedAsUnreadable(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)

	// readable: a healthy session with transcript + meta.
	writeSessionsFixtureSession(t, bucket, sidB,
		transcript.Header{CreatedAt: time.Now(), Model: "m"}, nil, schema.SessionMeta{Model: "m", TurnCount: 0}, nil, time.Now())

	// unreadable (missing transcript): a valid meta with no transcript file.
	if err := schema.SaveSessionMeta(bucket, schema.SessionMeta{ID: sidA}); err != nil {
		t.Fatal(err)
	}

	// unreadable (corrupt meta): a valid filename whose bytes are not JSON.
	corruptSID := newSessionsTestSID(t)
	corruptPath := filepath.Join(bucket, "sessions", corruptSID+".meta.json")
	writeFile(t, corruptPath, "{ this is not valid json")

	before := hashTree(t, base)

	res, err := ListSessions(context.Background(), base, SessionsOpts{})
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}

	// Each of the three primary identities appears exactly once, as a row or
	// as an unreadable entry — never twice, never zero times.
	readable := map[string]int{}
	for _, r := range res.Sessions {
		readable[r.SessionID]++
	}
	unreadable := map[string]int{}
	for _, u := range res.Unreadable {
		unreadable[u.SessionID]++
	}
	for _, sid := range []string{sidA, sidB, corruptSID} {
		if got := readable[sid] + unreadable[sid]; got != 1 {
			t.Errorf("session %s appears %d times across readable+unreadable, want exactly 1 (readable=%d unreadable=%d)",
				sid, got, readable[sid], unreadable[sid])
		}
	}
	if readable[sidB] != 1 {
		t.Errorf("healthy session %s should be readable, got readable=%d unreadable=%d", sidB, readable[sidB], unreadable[sidB])
	}
	if unreadable[corruptSID] != 1 {
		t.Fatalf("corrupt-meta session %s should be reported unreadable, got unreadable=%+v", corruptSID, res.Unreadable)
	}
	for _, u := range res.Unreadable {
		if u.SessionID != corruptSID {
			continue
		}
		if u.Error == "" {
			t.Error("corrupt-meta unreadable entry should carry a non-empty error")
		}
		if u.TranscriptRef == "" {
			t.Errorf("corrupt-meta unreadable entry should carry a transcript ref: %+v", u)
		}
	}

	if after := hashTree(t, base); after != before {
		t.Errorf("ListSessions mutated the state tree: before=%s after=%s", before, after)
	}
}

// Present-but-unloadable metadata shapes (symlink, directory) must appear in
// Unreadable rather than producing readable rows or being silently dropped.
func TestListSessions_UnloadableMetaListedAsUnreadable(t *testing.T) {
	for _, tc := range []struct {
		name      string
		setup     func(t *testing.T, metaPath, sid string)
		checkPath bool
	}{
		{
			name: "symlink",
			setup: func(t *testing.T, metaPath, sid string) {
				target := filepath.Join(t.TempDir(), sid+".meta.json")
				writeFile(t, target, `{"id":"`+sid+`"}`)
				if err := os.Symlink(target, metaPath); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "directory",
			setup: func(t *testing.T, metaPath, _ string) {
				if err := os.MkdirAll(metaPath, 0o755); err != nil {
					t.Fatal(err)
				}
			},
			checkPath: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			sessDir := filepath.Join(stateHomeBucket(base, hash1), "sessions")
			if err := os.MkdirAll(sessDir, 0o755); err != nil {
				t.Fatal(err)
			}
			sid := newSessionsTestSID(t)
			metaPath := filepath.Join(sessDir, sid+".meta.json")
			tc.setup(t, metaPath, sid)

			res, err := ListSessions(context.Background(), base, SessionsOpts{})
			if err != nil {
				t.Fatalf("ListSessions: %v", err)
			}
			if len(res.Sessions) != 0 {
				t.Fatalf("%s meta must not produce a readable row, got %+v", tc.name, res.Sessions)
			}
			if len(res.Unreadable) != 1 || res.Unreadable[0].SessionID != sid || res.Unreadable[0].Error == "" {
				t.Fatalf("unreadable = %+v, want one entry naming %s", res.Unreadable, sid)
			}
			if tc.checkPath && !strings.Contains(res.Unreadable[0].Error, metaPath) {
				t.Fatalf("unreadable error %q missing path %q", res.Unreadable[0].Error, metaPath)
			}
		})
	}
}

// An old session's transcript is never opened when --since excludes it: a
// deliberately malformed old transcript is neither a row nor Unreadable,
// while the same malformation on a session inside the window is reported.
func TestDoctorSessionsSinceSkipsOldTranscriptsUnread(t *testing.T) {
	base, root, child, _ := sessionsFixture(t)
	bucket := stateHomeBucket(base, hash1)
	corrupt := func(sid string, mtime time.Time) {
		t.Helper()
		writeSessionsFixtureSession(t, bucket, sid,
			transcript.Header{CreatedAt: mtime, Model: "anthropic/claude-a"}, nil,
			schema.SessionMeta{Model: "anthropic/claude-a"}, nil, mtime)
		path := filepath.Join(bucket, "sessions", sid+".transcript.jsonl")
		if err := os.WriteFile(path, []byte("not a transcript\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	oldBad := newSessionsTestSID(t)
	recentBad := newSessionsTestSID(t)
	corrupt(oldBad, time.Now().Add(-1000*time.Hour))
	corrupt(recentBad, time.Now().Add(-time.Hour))

	res, err := ListSessions(context.Background(), base, SessionsOpts{Since: 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, r := range res.Sessions {
		listed[r.SessionID] = true
	}
	if !listed[root] || !listed[child] || len(listed) != 2 {
		t.Errorf("rows = %v, want exactly root and child", listed)
	}
	unreadable := map[string]bool{}
	for _, u := range res.Unreadable {
		unreadable[u.SessionID] = true
	}
	if unreadable[oldBad] {
		t.Errorf("old malformed session was parsed despite being outside --since: %+v", res.Unreadable)
	}
	if !unreadable[recentBad] {
		t.Errorf("recent malformed session must still be reported unreadable: %+v", res.Unreadable)
	}
}

func TestDoctorSessionsStopsWhenContextCancelled(t *testing.T) {
	base, _, _, _ := sessionsFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := ListSessions(ctx, base, SessionsOpts{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if len(res.Sessions) != 0 || len(res.Unreadable) != 0 {
		t.Errorf("cancelled census returned partial data: %+v", res)
	}
}

// sessionModels reports the creation model and, when it differs, the current
// model.
func TestSessionModels(t *testing.T) {
	cases := []struct {
		name       string
		headerMeta string
		metaModel  string
		want       []string
	}{
		{"both empty", "", "", nil},
		{"header only", "claude-a", "", []string{"claude-a"}},
		{"meta only", "", "claude-b", []string{"claude-b"}},
		{"same model", "claude-a", "claude-a", []string{"claude-a"}},
		{"mismatched", "claude-a", "claude-b", []string{"claude-a", "claude-b"}},
	}
	for _, tc := range cases {
		got := sessionModels(tc.headerMeta, tc.metaModel)
		if len(got) != len(tc.want) {
			t.Errorf("%s: sessionModels(%q,%q) = %v, want %v", tc.name, tc.headerMeta, tc.metaModel, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("%s: sessionModels(%q,%q)[%d] = %q, want %q", tc.name, tc.headerMeta, tc.metaModel, i, got[i], tc.want[i])
			}
		}
	}
}

// A result call whose arguments do not parse has no outcome, the same as a
// session with no result call; a decision the call carries is surfaced.
func TestFormatOutcome(t *testing.T) {
	if got := formatOutcome(json.RawMessage(`{not json`)); got != "none" {
		t.Errorf("formatOutcome(malformed) = %q, want none", got)
	}
	plain := formatOutcome(json.RawMessage(`{"end_turn":true}`))
	decided := formatOutcome(json.RawMessage(`{"end_turn":true,"output":{"decision":"approve-sentinel"}}`))
	nextFinal := formatOutcome(json.RawMessage(`{"content":"done","next":"send_and_end_turn","output":{"decision":"approve-sentinel"}}`))
	nextContinue := formatOutcome(json.RawMessage(`{"content":"working","next":"send_and_continue"}`))
	if !strings.Contains(decided, "approve-sentinel") || !strings.HasPrefix(decided, plain) {
		t.Errorf("formatOutcome(decision) = %q, want %q plus the decision", decided, plain)
	}
	if nextFinal != "end_turn=true decision=approve-sentinel" {
		t.Errorf("nextFinal = %q, want end_turn=true decision=approve-sentinel", nextFinal)
	}
	if nextContinue != "end_turn=false" {
		t.Errorf("nextContinue = %q, want end_turn=false", nextContinue)
	}
}

// A session whose jobs or delegates journal cannot be read is listed as
// unreadable, never dropped and never shown as a healthy row.
func TestListSessionsReportsASessionWithACorruptJournalUnreadable(t *testing.T) {
	for _, journal := range []string{"jobs.jsonl", "delegates.jsonl"} {
		t.Run(journal, func(t *testing.T) {
			base := t.TempDir()
			bucket := stateHomeBucket(base, hash1)
			writeSessionsFixtureSession(t, bucket, sidA, transcript.Header{CreatedAt: time.Unix(1, 0).UTC()}, nil, schema.SessionMeta{}, nil, time.Unix(2, 0).UTC())
			writeFile(t, filepath.Join(bucket, "sessions", sidA, journal), "{not json}\n")
			res, err := ListSessions(context.Background(), base, SessionsOpts{})
			if err != nil {
				t.Fatalf("ListSessions: %v", err)
			}
			if len(res.Sessions) != 0 || len(res.Unreadable) != 1 || res.Unreadable[0].SessionID != sidA {
				t.Fatalf("sessions = %d, unreadable = %+v; want the session listed unreadable", len(res.Sessions), res.Unreadable)
			}
		})
	}
}

func TestOutcomeHintPassesThroughBareTextQuietYield(t *testing.T) {
	t.Parallel()
	acceptedState := json.RawMessage(`{"communicate_accepted":true,"communicate_end_turn":true}`)
	prior := communicateCall(true, "approve")
	accepted := healthToolResult(prior.ToolCall.ID, "communicate", nil, false)
	accepted.ToolResult.ToolState = acceptedState
	entries := []transcript.Entry{
		{Turn: schema.Turn{Format: schema.TurnFormatIdentity, TurnID: "turn_1", Kind: schema.TurnUserInput, Message: llm.User("ship it")}},
		{Turn: schema.Turn{Format: schema.TurnFormatIdentity, TurnID: "turn_1", Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{prior}}}},
		{Turn: schema.Turn{Format: schema.TurnFormatIdentity, TurnID: "turn_1", Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{accepted}}}},
		{Turn: schema.Turn{Format: schema.TurnFormatIdentity, TurnID: "turn_1", Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{Status: schema.TurnCompleted}}},
		{Turn: schema.Turn{Format: schema.TurnFormatIdentity, TurnID: "turn_2", Kind: schema.TurnSteering, SteeringKind: events.SteeringKindNotification, Message: llm.User("job finished")}},
		{Turn: schema.Turn{Format: schema.TurnFormatIdentity, TurnID: "turn_2", Kind: schema.TurnAssistant, QuietYield: true, Message: llm.Assistant("Noted in prose.")}},
		{Turn: schema.Turn{Format: schema.TurnFormatIdentity, TurnID: "turn_2", Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{Status: schema.TurnCompleted}}},
	}
	if got := outcomeHint(transcriptDoc{Entries: entries}, "communicate"); got != "end_turn=true decision=approve" {
		t.Fatalf("outcomeHint across bare-text QuietYield = %q, want %q", got, "end_turn=true decision=approve")
	}
}

type measuredHistory struct {
	transcript.History
	reader io.Reader
}

func (h measuredHistory) Read(p []byte) (int, error) {
	return h.reader.Read(p)
}

// TestListSessions_BoundedTranscriptRead proves a sessions row reads only the
// transcript header plus a bounded entry tail: with the tail bound shrunk far
// below a large transcript, the row still carries the header's facts and the
// final result-tool outcome, while the bytes read from the transcript stay
// far below the file's size — a full scan walks the whole file.
// Not parallel: overrides sessionRowTranscriptTailBytes and the transcript
// open seam.
func TestListSessions_BoundedTranscriptRead(t *testing.T) {
	origTail, origOpen := sessionRowTranscriptTailBytes, openDoctorTranscriptFile
	sessionRowTranscriptTailBytes = 8 << 10
	var counting *agenttest.CountingReadSeekCloser
	openDoctorTranscriptFile = func(ctx context.Context, path string) (transcript.History, error) {
		file, err := origOpen(ctx, path)
		if err != nil {
			return nil, err
		}
		counting = &agenttest.CountingReadSeekCloser{ReadSeekCloser: file}
		return measuredHistory{file, counting}, nil
	}
	t.Cleanup(func() {
		sessionRowTranscriptTailBytes = origTail
		openDoctorTranscriptFile = origOpen
	})

	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid := newSessionsTestSID(t)
	createdAt := time.Now().Add(-2 * time.Hour).UTC()
	padding := schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText(strings.Repeat("p", 4096))}})
	turns := make([]schema.Turn, 64)
	for i := range turns {
		turns[i] = padding
	}
	turns = append(turns, schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{communicateCall(true, "approve")}}))
	writeSessionsFixtureSession(t, bucket, sid, transcript.Header{CreatedAt: createdAt, Model: "anthropic/claude-a"}, turns, schema.SessionMeta{Model: "anthropic/claude-a", TurnCount: len(turns)}, nil, time.Now())
	transcriptPath := filepath.Join(bucket, "sessions", sid+".transcript.jsonl")
	info, err := os.Stat(transcriptPath)
	if err != nil {
		t.Fatal(err)
	}

	res, err := ListSessions(context.Background(), base, SessionsOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Sessions) != 1 || len(res.Unreadable) != 0 {
		t.Fatalf("sessions = %d, unreadable = %+v", len(res.Sessions), res.Unreadable)
	}
	row := res.Sessions[0]
	if !row.StartedAt.Equal(createdAt) {
		t.Errorf("StartedAt = %s, want the header's %s", row.StartedAt, createdAt)
	}
	if len(row.Models) != 1 || row.Models[0] != "anthropic/claude-a" {
		t.Errorf("Models = %v, want [anthropic/claude-a] from the header", row.Models)
	}
	if row.Outcome != "end_turn=true decision=approve" {
		t.Errorf("Outcome = %q, want end_turn=true decision=approve from the tail's final turn", row.Outcome)
	}
	if counting == nil {
		t.Fatal("transcript open seam was never called, so no read could be counted")
	}
	if counting.Bytes >= info.Size()/2 {
		t.Fatalf("transcript read %d of %d bytes (tail bound %d); a bounded header+tail read must stay under half the file", counting.Bytes, info.Size(), sessionRowTranscriptTailBytes)
	}
}

// TestListSessions_BoundedJobsScan proves the jobs scan is bounded to the
// journal's head: with the bound shrunk, a corrupt line beyond the window no
// longer fails the session's row, while the retired delegate activation record
// at the head — what the failures fold exists to find — still reports.
// Not parallel: overrides legacyFailureScanMaxBytes.
func TestListSessions_BoundedJobsScan(t *testing.T) {
	origMax := legacyFailureScanMaxBytes
	legacyFailureScanMaxBytes = 512
	t.Cleanup(func() { legacyFailureScanMaxBytes = origMax })

	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid := newSessionsTestSID(t)
	startedAt := time.Unix(100, 0).UTC()
	writeSessionsFixtureSession(t, bucket, sid,
		transcript.Header{CreatedAt: time.Unix(1, 0).UTC()},
		[]schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("go")}})},
		schema.SessionMeta{}, legacyFailureJournalEvents(sid, startedAt), time.Unix(2, 0).UTC())

	jobsPath := filepath.Join(bucket, "sessions", sid, "jobs.jsonl")
	// The corrupt line is the one byte sequence the Store cannot write, so it
	// lands raw after the Store-shaped fixture lines, beyond the head window:
	// a full scan fails the session on it, the bounded scan never reaches it.
	appendRawLine(t, jobsPath, "{not json}\n")

	res, err := ListSessions(context.Background(), base, SessionsOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Sessions) != 1 || len(res.Unreadable) != 0 {
		t.Fatalf("sessions = %d, unreadable = %+v; the corrupt line beyond the window must not fail the row", len(res.Sessions), res.Unreadable)
	}
	if !hasFailureCode(res.Sessions[0].Failures, "legacy_delegate_state") {
		t.Fatalf("Failures = %+v, want the head-window legacy delegate activation reported", res.Sessions[0].Failures)
	}
}

// TestListSessions_OverBoundTranscriptCorruptInWindowStaysUnreadable pins the
// window's unreadable-session contract: a transcript past the tail bound
// with a corrupt complete line inside the window fails the row exactly as the
// full scan would.
// Not parallel: overrides sessionRowTranscriptTailBytes.
func TestListSessions_OverBoundTranscriptCorruptInWindowStaysUnreadable(t *testing.T) {
	origTail := sessionRowTranscriptTailBytes
	sessionRowTranscriptTailBytes = 8 << 10
	t.Cleanup(func() { sessionRowTranscriptTailBytes = origTail })

	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid := newSessionsTestSID(t)
	padding := schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText(strings.Repeat("p", 4096))}})
	turns := make([]schema.Turn, 8)
	for i := range turns {
		turns[i] = padding
	}
	writeSessionsFixtureSession(t, bucket, sid, transcript.Header{CreatedAt: time.Unix(1, 0).UTC()}, turns, schema.SessionMeta{}, nil, time.Unix(2, 0).UTC())
	appendRawLine(t, filepath.Join(bucket, "sessions", sid+".transcript.jsonl"), "{not json}\n")

	res, err := ListSessions(context.Background(), base, SessionsOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Sessions) != 0 || len(res.Unreadable) != 1 || res.Unreadable[0].SessionID != sid {
		t.Fatalf("sessions = %d, unreadable = %+v; the corrupt line inside the window must fail the row", len(res.Sessions), res.Unreadable)
	}
}

// TestListSessions_OutcomeBeyondFirstTailWindow proves the tail window grows
// until it holds the last assistant record: a session whose final assistant
// turn sits outside the first window still reports its true outcome instead
// of degrading to "none".
// Not parallel: overrides sessionRowTranscriptTailBytes.
func TestListSessions_OutcomeBeyondFirstTailWindow(t *testing.T) {
	origTail := sessionRowTranscriptTailBytes
	sessionRowTranscriptTailBytes = 8 << 10
	t.Cleanup(func() { sessionRowTranscriptTailBytes = origTail })

	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid := newSessionsTestSID(t)
	// The last assistant turn sits ~12 KiB before the end — outside the
	// first 8 KiB window, inside the second — with only user padding after
	// it, which the outcome hint's backward walk skips.
	turns := make([]schema.Turn, 8)
	for i := range turns {
		turns[i] = schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText(strings.Repeat("p", 4096))}})
	}
	turns = append(turns, schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{communicateCall(true, "approve")}}))
	for range 3 {
		turns = append(turns, schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText(strings.Repeat("p", 4096))}}))
	}
	writeSessionsFixtureSession(t, bucket, sid, transcript.Header{CreatedAt: time.Unix(1, 0).UTC(), Model: "m"}, turns, schema.SessionMeta{Model: "m", TurnCount: len(turns)}, nil, time.Unix(2, 0).UTC())

	res, err := ListSessions(context.Background(), base, SessionsOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Sessions) != 1 || len(res.Unreadable) != 0 {
		t.Fatalf("sessions = %d, unreadable = %+v", len(res.Sessions), res.Unreadable)
	}
	if got := res.Sessions[0].Outcome; got != "end_turn=true decision=approve" {
		t.Errorf("Outcome = %q, want the assistant turn beyond the first window's end_turn=true decision=approve", got)
	}
}

func TestRootBareTextFallbackOutcomeHint(t *testing.T) {
	entries := finalReplyThenQuietEntries()
	if got := outcomeHint(transcriptDoc{Entries: entries}, "communicate"); got != "end_turn=true decision=approve" {
		t.Errorf("outcome after quiet yield = %q", got)
	}
	entries[0] = acceptedBareTextEntry(t)
	if got := outcomeHint(transcriptDoc{Entries: entries[:1]}, "communicate"); got != "end_turn=true" {
		t.Errorf("standalone bare-text outcome = %q", got)
	}
	if got := outcomeHint(transcriptDoc{Entries: entries}, "communicate"); got != "end_turn=true" {
		t.Errorf("bare-text outcome = %q", got)
	}
}

func TestRootBareTextFallbackOutcomeBeyondTrailingQuietTail(t *testing.T) {
	origTail := sessionRowTranscriptTailBytes
	sessionRowTranscriptTailBytes = 8 << 10
	t.Cleanup(func() { sessionRowTranscriptTailBytes = origTail })
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid := newSessionsTestSID(t)
	entries := finalReplyThenQuietEntries()
	turns := []schema.Turn{entries[0].Turn}
	for range 3 {
		turns = append(turns, schema.NewTurn(schema.TurnUserInput, llm.User(strings.Repeat("p", 4096))))
	}
	turns = append(turns, entries[1].Turn)
	writeSessionsFixtureSession(t, bucket, sid, transcript.Header{CreatedAt: time.Unix(1, 0).UTC(), Model: "m"}, turns, schema.SessionMeta{Model: "m", TurnCount: len(turns)}, nil, time.Unix(2, 0).UTC())
	res, err := ListSessions(context.Background(), base, SessionsOpts{})
	if err != nil || len(res.Sessions) != 1 {
		t.Fatalf("sessions=%+v err=%v", res, err)
	}
	if got := res.Sessions[0].Outcome; got != "end_turn=true decision=approve" {
		t.Fatalf("outcome=%q", got)
	}
}

func TestOutcomeHintHealedVisibleReply(t *testing.T) {
	entries := finalReplyThenQuietEntries()
	healed := healthToolCall("healed", "communicate", `{}`)
	healed.ToolCall.RawArguments = `{message:"Recovered answer","output":{"decision":"reject"}}`
	entries = append(entries[:1], transcript.Entry{Turn: schema.NewTurn(schema.TurnAssistant, llm.Message{Content: []llm.ContentPart{healed}})}, entries[1])
	if got := outcomeHint(transcriptDoc{Entries: entries}, "communicate"); got != "end_turn=true decision=reject" {
		t.Errorf("healed outcome=%q", got)
	}
	if got := finalEndTurnIndex(entries, "communicate", pairToolResults(entries)); got != 1 {
		t.Errorf("healed final index=%d, want 1", got)
	}
}

// Not parallel: overrides sessionRowTranscriptTailBytes.
func TestDoctorOutcomeAfterRejectedStructuredReply(t *testing.T) {
	origTail := sessionRowTranscriptTailBytes
	sessionRowTranscriptTailBytes = 8 << 10
	t.Cleanup(func() { sessionRowTranscriptTailBytes = origTail })

	for _, result := range []struct {
		name               string
		isError            bool
		state              json.RawMessage
		content            any
		legacyFallback     bool
		completionAccepted bool
	}{
		{name: "missing_required_output", isError: true},
		{name: "lost_terminal_capture", state: json.RawMessage(`{"communicate_accepted":false,"communicate_end_turn":true}`)},
		{name: "quiet_result", state: json.RawMessage(`{"communicate_accepted":true,"communicate_end_turn":true,"communicate_quiet":true}`)},
		{name: "legacy_quiet_result", content: `{"accepted":true,"end_turn":true,"quiet":true}`},
		{name: "legacy_no_verdict", content: `{}`, legacyFallback: true},
		{name: "stop_hook_pending_unsettled", state: json.RawMessage(`{"communicate_accepted":true,"communicate_end_turn":true,"communicate_boundary_pending":true}`)},
		{name: "stop_hook_completed_accepted", state: json.RawMessage(`{"communicate_accepted":true,"communicate_end_turn":true,"communicate_boundary_pending":true}`), completionAccepted: true},
	} {
		t.Run(result.name, func(t *testing.T) {
			for _, tc := range []struct {
				name         string
				earlierReply bool
				reuseCallID  bool
				wantOutcome  string
				wantBoundary int
			}{
				{name: "only_attempt", wantOutcome: "none", wantBoundary: -1},
				{name: "earlier_reply", earlierReply: true, wantOutcome: "end_turn=true decision=approve", wantBoundary: 0},
				{name: "earlier_reply_reused_id", earlierReply: true, reuseCallID: true, wantOutcome: "end_turn=true decision=approve", wantBoundary: 0},
			} {
				t.Run(tc.name, func(t *testing.T) {
					const attemptID = "attempt"
					var turns []schema.Turn
					if tc.earlierReply {
						prior := communicateCall(true, "approve")
						if tc.reuseCallID {
							prior.ToolCall.ID = attemptID
						}
						accepted := healthToolResult(prior.ToolCall.ID, "communicate", nil, false)
						accepted.ToolResult.ToolState = json.RawMessage(`{"communicate_accepted":true,"communicate_end_turn":true}`)
						turns = append(turns,
							schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{prior}}),
							schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{accepted}}),
						)
					}
					// Keep the earlier reply outside the first tail window.
					turns = append(turns, schema.NewTurn(schema.TurnUserInput, llm.User(strings.Repeat("p", 12<<10))))
					wantOutcome, wantBoundary := tc.wantOutcome, tc.wantBoundary
					if result.legacyFallback || result.completionAccepted {
						wantOutcome, wantBoundary = "end_turn=true", len(turns)
					}
					reply := healthToolCall(attemptID, "communicate", `{"message":"done"}`)
					verdict := healthToolResult(attemptID, "communicate", result.content, result.isError)
					verdict.ToolResult.ToolState = result.state
					assistantTurn := schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{reply}})
					resultTurn := schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{verdict}})
					assistantTurn.Format, assistantTurn.TurnID = schema.TurnFormatIdentity, "turn_attempt"
					resultTurn.Format, resultTurn.TurnID = schema.TurnFormatIdentity, "turn_attempt"
					turns = append(turns, assistantTurn, resultTurn)
					if result.completionAccepted {
						turns = append(turns, schema.Turn{
							Format: schema.TurnFormatIdentity,
							TurnID: "turn_attempt",
							Kind:   schema.TurnCompletion,
							Completion: &schema.TurnCompletionInfo{
								Status:                    schema.TurnCompleted,
								AcceptedCommunicateCallID: attemptID,
							},
						})
					}
					base := t.TempDir()
					bucket := stateHomeBucket(base, hash1)
					sid := newSessionsTestSID(t)
					meta := schema.SessionMeta{TurnCount: len(turns)}
					writeSessionsFixtureSession(t, bucket, sid, transcript.Header{CreatedAt: time.Unix(1, 0).UTC()}, turns, meta, nil, time.Unix(2, 0).UTC())
					doc, err := loadRecordedTranscriptContext(t.Context(), filepath.Join(bucket, "sessions", sid+".transcript.jsonl"))
					if err != nil {
						t.Fatal(err)
					}
					if got := outcomeHint(doc, "communicate"); got != wantOutcome {
						t.Errorf("full outcome = %q, want %q", got, wantOutcome)
					}
					if got := finalEndTurnIndex(doc.Entries, "communicate", pairToolResults(doc.Entries)); got != wantBoundary {
						t.Errorf("final boundary = %d, want %d", got, wantBoundary)
					}
					rows, err := ListSessions(t.Context(), base, SessionsOpts{})
					if err != nil || len(rows.Sessions) != 1 || len(rows.Unreadable) != 0 {
						t.Fatalf("ListSessions = %+v, %v", rows, err)
					}
					if got := rows.Sessions[0].Outcome; got != wantOutcome {
						t.Errorf("tail outcome = %q, want %q", got, wantOutcome)
					}
				})
			}
		})
	}
}

func TestOutcomeHintMultiRoundQuietWakePreservesEarlierReply(t *testing.T) {
	t.Parallel()
	quietState := json.RawMessage(`{"communicate_accepted":true,"communicate_end_turn":true,"communicate_quiet":true}`)
	acceptedState := json.RawMessage(`{"communicate_accepted":true,"communicate_end_turn":true}`)
	stamped := func(turnID string, turn schema.Turn) schema.Turn {
		turn.Format = schema.TurnFormatIdentity
		turn.TurnID = turnID
		return turn
	}

	for _, tc := range []struct {
		name              string
		earlierReply      bool
		quietWakeFinishes bool
		wantOutcome       string
	}{
		{
			name:              "multi_round_quiet_wake_preserves_prior_decision",
			earlierReply:      true,
			quietWakeFinishes: true,
			wantOutcome:       "end_turn=true decision=approve",
		},
		{
			name:              "newer_unquiet_execution_without_reply_reports_none",
			earlierReply:      true,
			quietWakeFinishes: false,
			wantOutcome:       "none",
		},
		{
			name:              "unquiet_earlier_execution_before_multi_round_quiet_wake_stays_none",
			earlierReply:      false,
			quietWakeFinishes: true,
			wantOutcome:       "none",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var turns []schema.Turn
			if tc.earlierReply {
				prior := communicateCall(true, "approve")
				accepted := healthToolResult(prior.ToolCall.ID, "communicate", nil, false)
				accepted.ToolResult.ToolState = acceptedState
				turns = append(turns,
					stamped("turn_1", schema.NewTurn(schema.TurnUserInput, llm.User("ship it"))),
					stamped("turn_1", schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{prior}})),
					stamped("turn_1", schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{accepted}})),
					schema.Turn{Format: schema.TurnFormatIdentity, TurnID: "turn_1", Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{Status: schema.TurnCompleted}},
				)
			} else {
				inspect := healthToolCall("init-read", "read_file", `{"file_path":"a.go"}`)
				inspectRes := healthToolResult("init-read", "read_file", "package a", false)
				turns = append(turns,
					stamped("turn_1", schema.NewTurn(schema.TurnUserInput, llm.User("inspect"))),
					stamped("turn_1", schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{inspect}})),
					stamped("turn_1", schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{inspectRes}})),
					schema.Turn{Format: schema.TurnFormatIdentity, TurnID: "turn_1", Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{Status: schema.TurnCompleted}},
				)
			}

			notify := stamped("turn_2", schema.NewTurn(schema.TurnSteering, llm.User(strings.Repeat("n", 12<<10))))
			notify.SteeringKind = events.SteeringKindNotification
			inspectJob := healthToolCall("wake-inspect", "read_transcript", `{"transcript_ref":"job:1"}`)
			inspectJobRes := healthToolResult("wake-inspect", "read_transcript", "ok", false)
			turns = append(turns,
				notify,
				stamped("turn_2", schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{inspectJob}})),
				stamped("turn_2", schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{inspectJobRes}})),
			)
			if tc.quietWakeFinishes {
				quietCall := healthToolCall("wake-quiet", "communicate", `{}`)
				quietRes := healthToolResult("wake-quiet", "communicate", nil, false)
				quietRes.ToolResult.ToolState = quietState
				turns = append(turns,
					stamped("turn_2", schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{quietCall}})),
					stamped("turn_2", schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{quietRes}})),
					schema.Turn{Format: schema.TurnFormatIdentity, TurnID: "turn_2", Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{Status: schema.TurnCompleted}},
				)
			}

			base := t.TempDir()
			bucket := stateHomeBucket(base, hash1)
			sid := newSessionsTestSID(t)
			meta := schema.SessionMeta{TurnCount: len(turns)}
			writeSessionsFixtureSession(t, bucket, sid, transcript.Header{CreatedAt: time.Unix(1, 0).UTC()}, turns, meta, nil, time.Unix(2, 0).UTC())

			doc, err := loadRecordedTranscriptContext(t.Context(), filepath.Join(bucket, "sessions", sid+".transcript.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			if got := outcomeHint(doc, "communicate"); got != tc.wantOutcome {
				t.Errorf("full outcome = %q, want %q", got, tc.wantOutcome)
			}
			rows, err := ListSessions(t.Context(), base, SessionsOpts{})
			if err != nil || len(rows.Sessions) != 1 || len(rows.Unreadable) != 0 {
				t.Fatalf("ListSessions = %+v, %v", rows, err)
			}
			if got := rows.Sessions[0].Outcome; got != tc.wantOutcome {
				t.Errorf("tail outcome = %q, want %q", got, tc.wantOutcome)
			}
		})
	}
}

// sharedRootFixture builds one root session with a delegates.jsonl and N child
// sessions whose meta.JobTreeRootSessionID all point at that root — the shape
// ListSessions sweeps on a real state root, where one multi-megabyte delegate
// journal is shared by many child rows.
// sharedRootFixtureTB builds the shared-root fixture over testing.TB so both
// the test and the benchmark can build the same shape.
func sharedRootFixtureTB(t testing.TB, children int) (base, root string) {
	t.Helper()
	base = t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	root = newSessionsTestSID(t)
	now := time.Now()

	// root session with a delegate journal (one created delegate)
	sharedChild := newSessionsTestSID(t)
	writeSessionsFixtureSession(t, bucket, root,
		transcript.Header{CreatedAt: now.Add(-2 * time.Hour), Model: "anthropic/claude-a"},
		nil,
		schema.SessionMeta{Model: "anthropic/claude-a", TurnCount: 0},
		nil,
		now.Add(-1*time.Hour),
	)
	writeDelegateEvents(t, bucket+"/sessions/"+root+"/delegates.jsonl", []delegatestore.Event{
		{Kind: delegatestore.EventDelegateCreated, DelegateID: "del1", Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
			ChildSessionID:   sharedChild,
			TranscriptRef:    "proj:" + hash1 + ":" + sharedChild,
			OwnerSessionID:   root,
			VisibleSessionID: root,
			Task:             "shared root child",
			AgentType:        "subagent",
			ToolNameCeiling:  []string{"communicate"},
			Resumable:        true,
		}}},
	})

	for range children {
		sid := newSessionsTestSID(t)
		writeSessionsFixtureSession(t, bucket, sid,
			transcript.Header{CreatedAt: now.Add(-90 * time.Minute), Model: "anthropic/claude-a", ParentSessionID: root},
			nil,
			schema.SessionMeta{Model: "anthropic/claude-a", TurnCount: 0, IsSubagent: true, JobTreeRootSessionID: root},
			nil,
			now.Add(-1*time.Hour),
		)
	}
	return base, root
}

// TestListSessions_SharedRootDelegatesReadOnce proves the shared-root delegates
// journal is read and folded once per ListSessions sweep, not once per child
// session. On the pre-fix code every child row re-reads and re-folds the same
// file (the measured 18x refold on a real state root), so delegateJournalReads
// grows linearly with child count; the fix must collapse it to one read for the
// shared root plus one per session with no root override (self).
func TestListSessions_SharedRootDelegatesReadOnce(t *testing.T) {
	const children = 8
	base, _ := sharedRootFixtureTB(t, children)

	reset := instrumentDelegateJournalReads(t)
	res, err := ListSessions(context.Background(), base, SessionsOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Sessions) != children+1 {
		t.Fatalf("sessions = %d, want %d", len(res.Sessions), children+1)
	}
	reads := reset()
	// root + shared root read once = 2 distinct delegate journal reads;
	// the pre-fix code performs one per session (children+1 = 9).
	if reads > 2 {
		t.Fatalf("shared-root delegates journal read %d times during one sweep, want <= 2 (root + shared root, each once)", reads)
	}
}

// instrumentDelegateJournalReads swaps the delegate-journal read hook for a
// counting version and returns a function reporting the count of reads that
// occurred since the swap. Mirrors the openDoctorTranscriptFile hook
// convention: a package-level function var, production code never assigns it.
func instrumentDelegateJournalReads(t *testing.T) (report func() int) {
	t.Helper()
	orig := delegateJournalRead
	var reads int
	delegateJournalRead = func(path string) {
		reads++
		orig(path)
	}
	t.Cleanup(func() { delegateJournalRead = orig })
	return func() int { return reads }
}

// BenchmarkListSessionsSharedRoot measures the sweep over one root plus 18
// children sharing that root's delegates journal — the shape measured on a
// real state root where the pre-cache code re-folded the 1.7MB journal 18
// times (~10.6s for 50 sessions). The cache must collapse the shared-root
// fold to one; this benchmark documents the per-sweep cost so a regression
// (per-child refold) shows up as a step change in ns/op.
func BenchmarkListSessionsSharedRoot(b *testing.B) {
	const children = 18
	base, _ := sharedRootFixtureTB(b, children)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ListSessions(context.Background(), base, SessionsOpts{}); err != nil {
			b.Fatal(err)
		}
	}
}

func TestListSessionsIdleHistory(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	root := stateHomeBucket(base, hash1)
	id := newSessionsTestSID(t)
	path, plain := transcripttest.SeedIdle(t, root, id)
	if err := schema.SaveSessionMeta(root, schema.SessionMeta{ID: id}); err != nil {
		t.Fatal(err)
	}
	archive, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	check := func(ctx context.Context, generation os.FileInfo) {
		t.Helper()
		res, err := ListSessions(ctx, base, SessionsOpts{})
		if err != nil || len(res.Sessions) != 1 || len(res.Unreadable) != 0 {
			t.Fatalf("sessions: %d, unreadable: %+v, err: %v", len(res.Sessions), res.Unreadable, err)
		}
		row := res.Sessions[0]
		if row.SessionID != id || row.TranscriptBytes != int64(len(plain)) || !row.LastActivity.Equal(generation.ModTime()) {
			t.Errorf("row %s: %d bytes at %v, want %s: %d bytes at %v", row.SessionID, row.TranscriptBytes, row.LastActivity, id, len(plain), generation.ModTime())
		}
	}
	check(t.Context(), archive)
	ctx := filecheck.With(t.Context(), func(name string, f *os.File) error {
		if name != path {
			return nil
		}
		if err := os.Rename(path, path+".moved"); err != nil {
			return err
		}
		return os.WriteFile(path, plain, 0o600)
	})
	check(ctx, archive)
	restored, err := os.Stat(path)
	if err != nil || os.SameFile(archive, restored) {
		t.Fatalf("restore: %v", err)
	}
	check(t.Context(), restored)
}

func TestIdleDoctorWindow(t *testing.T) {
	t.Parallel()
	path, _ := transcripttest.SeedIdle(t, t.TempDir(), "doctor", schema.NewTurn(schema.TurnAssistant, llm.Assistant("final")))
	var checked *os.File
	ctx := filecheck.With(t.Context(), func(name string, f *os.File) error {
		checked = f
		return os.Rename(name, name+".moved")
	})
	window, ok, err := loadTranscriptWindow(ctx, path, "last:1")
	if err != nil || !ok || window.total != 2 || window.rendered != 1 || len(window.entries) != 1 || window.entries[0].Turn.Kind != schema.TurnAssistant {
		t.Errorf("window: %d entries of %d, %v, %v", len(window.entries), window.total, ok, err)
	}
	if _, err := checked.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Errorf("descriptor after range: %v", err)
	}
	path += ".moved"
	row, _, err := loadSessionRowTranscript(ctx, path, "")
	if err != nil || row.Header.SessionID != "doctor" || len(row.Entries) != 2 {
		t.Errorf("row after rename: %d entries, %v", len(row.Entries), err)
	}
	if _, err := checked.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Errorf("descriptor after row: %v", err)
	}
	if err := os.Truncate(path+".moved", 16); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadTranscriptWindow(ctx, path+".moved", "last:1"); !errors.Is(err, transcript.ErrArchiveRead) {
		t.Errorf("corrupt archive: %v", err)
	}
	if _, err := checked.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Errorf("descriptor after error: %v", err)
	}
}
