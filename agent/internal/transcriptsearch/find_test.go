package transcriptsearch

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/llm"
)

// marshalFind runs the search and returns the JSON-marshaled wire bytes (the
// exact shape the model sees).
func marshalFind(t *testing.T, deps findHost, req Request) []byte {
	t.Helper()
	env, err := deps.find(context.Background(), req)
	if err != nil {
		t.Fatalf("find %+v: %v", req, err)
	}
	b, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal find result: %v", err)
	}
	return b
}

// decodeEnvelope decodes the marshaled JSON into a map.
func decodeEnvelope(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	return m
}

// matchesFromEnvelope extracts the "matches" array from a decoded envelope.
func matchesFromEnvelope(t *testing.T, env map[string]any) []map[string]any {
	t.Helper()
	raw, ok := env["matches"]
	if !ok {
		t.Fatal("envelope missing 'matches' key")
	}
	ifaces, ok := raw.([]any)
	if !ok {
		t.Fatalf("'matches' is not an array: %T", raw)
	}
	out := make([]map[string]any, len(ifaces))
	for i, v := range ifaces {
		m, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("match[%d] is not a map: %T", i, v)
		}
		out[i] = m
	}
	return out
}

// --- TestFind_CatalogTrimmedAndOrdered ---

// TestFind_CatalogTrimmedAndOrdered verifies that:
//   - sessions are returned newest-first
//   - the current session sorts last regardless of UpdatedAt
//   - the 5 always-present fields are present in each record
//   - fields that were removed from the spec (session_id, model, profile_id,
//     created_at, default_read, has_transcript) are absent from the wire JSON
func TestFormatSessionFindings(t *testing.T) {
	t.Parallel()
	scanned := 42
	env := Envelope{
		ScopeApplied: "current_project",
		Scanned:      &scanned,
		Matches: []SessionRecord{
			{
				TranscriptRef: "local:01ABC",
				Kind:          "delegate",
				Title:         "Investigate parser test",
				UpdatedAt:     time.Date(2026, 6, 14, 15, 4, 0, 0, time.UTC),
				ApproxTurns:   12,
				Project:       "evener",
				Snippets:      []Snippet{{Seq: 9, Role: "assistant", Snippet: "the lexer drops trailing newlines"}},
			},
		},
	}

	out := FormatFindings(env)
	if strings.Contains(out, "{") || strings.Contains(out, `"transcript_ref"`) || strings.Contains(out, "matches") {
		t.Fatalf("findings must be plain text, not JSON:\n%s", out)
	}
	for _, want := range []string{"local:01ABC", "Investigate parser test", "delegate", "12", "the lexer drops trailing newlines", "current_project", "42"} {
		if !strings.Contains(out, want) {
			t.Fatalf("findings missing %q:\n%s", want, out)
		}
	}

	if got := FormatFindings(Envelope{ScopeApplied: "current_project"}); !strings.Contains(got, "No matching sessions") {
		t.Fatalf("empty findings should say so: %q", got)
	}
}

func TestFind_CatalogTrimmedAndOrdered(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)

	now := time.Now().UTC().Truncate(time.Second)

	// OLDER is the oldest but will sort first because it's the current session.
	// But the current session should sort LAST per spec.
	//
	// We write:
	//   02wMz5Txv1C3Hut0M8GCeB: updated now-2h (not current)
	//   02wMz5Txv2enqVTitaig6F: updated now-1h (not current; this is newest non-current)
	//   02wMz5TxvEMoJEDTDGOTil: updated now (this is current; must sort last)
	//
	// Expected order: 02wMz5Txv2enqVTitaig6F (newest non-current), 02wMz5Txv1C3Hut0M8GCeB, 02wMz5TxvEMoJEDTDGOTil (current last).
	specOlder := transcripttest.SessionSpec{
		ID:        "02wMz5Txv1C3Hut0M8GCeB",
		Name:      "older session",
		UpdatedAt: now.Add(-2 * time.Hour),
	}
	specNewer := transcripttest.SessionSpec{
		ID:        "02wMz5Txv2enqVTitaig6F",
		Name:      "newer session",
		UpdatedAt: now.Add(-1 * time.Hour),
	}
	specCurrent := transcripttest.SessionSpec{
		ID:        "02wMz5TxvEMoJEDTDGOTil",
		Name:      "current session",
		UpdatedAt: now,
	}

	transcripttest.SeedSessionSpec(t, dir, specOlder, "older text")
	transcripttest.SeedSessionSpec(t, dir, specNewer, "newer text")
	transcripttest.SeedSessionSpec(t, dir, specCurrent, "current text")

	deps := findHost{stateDir: dir, sessionID: "02wMz5TxvEMoJEDTDGOTil"}
	b := marshalFind(t, deps, Request{})
	env := decodeEnvelope(t, b)

	matches := matchesFromEnvelope(t, env)
	if len(matches) < 3 {
		t.Fatalf("expected at least 3 matches, got %d", len(matches))
	}

	// Verify ordering: newest non-current first, current last.
	if matches[0]["transcript_ref"] != "local:02wMz5Txv2enqVTitaig6F" {
		t.Errorf("match[0] should be 02wMz5Txv2enqVTitaig6F (newest non-current), got %v", matches[0]["transcript_ref"])
	}
	if matches[1]["transcript_ref"] != "local:02wMz5Txv1C3Hut0M8GCeB" {
		t.Errorf("match[1] should be 02wMz5Txv1C3Hut0M8GCeB, got %v", matches[1]["transcript_ref"])
	}
	if matches[2]["transcript_ref"] != "local:02wMz5TxvEMoJEDTDGOTil" {
		t.Errorf("match[2] should be 02wMz5TxvEMoJEDTDGOTil (current, sorts last), got %v", matches[2]["transcript_ref"])
	}

	// Verify is_current is set only on the live session.
	if matches[2]["is_current"] != true {
		t.Errorf("match[2] (current) should have is_current=true, got %v", matches[2]["is_current"])
	}
	if matches[0]["is_current"] == true {
		t.Errorf("match[0] (not current) should not have is_current=true")
	}

	// Verify the 5 always-present fields are present.
	for i, m := range matches {
		for _, field := range []string{"transcript_ref", "kind", "title", "updated_at", "approx_turns"} {
			if _, ok := m[field]; !ok {
				t.Errorf("match[%d] missing required field %q", i, field)
			}
		}
	}

	// Verify removed fields are absent from the wire JSON.
	raw := string(b)
	for _, banned := range []string{"session_id", `"model"`, "profile_id", "created_at", "default_read", "has_transcript"} {
		if strings.Contains(raw, banned) {
			t.Errorf("wire JSON contains banned field %q", banned)
		}
	}
}

// --- TestFind_QuerySearch ---

// TestFind_QuerySearch verifies that:
//   - a query matching session metadata returns that session (metadata hits now
//     carry a bounded prompt/title snippet)
//   - a query matching only transcript content returns that session with snippets
//   - scanned is set when a content scan ran
func TestFind_QuerySearch(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	now := time.Now().UTC().Truncate(time.Second)

	// 02wMz5Txv47YP64RR3B9YJ: matches via name (metadata match — should not require content scan).
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{
		ID:        "02wMz5Txv47YP64RR3B9YJ",
		Name:      "uniqueMetaToken session",
		UpdatedAt: now.Add(-2 * time.Hour),
	}, "unrelated content")

	// 02wMz5Txv5aIxgf9yVdd0N: matches only in transcript content (title/prompt has no match).
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{
		ID:        "02wMz5Txv5aIxgf9yVdd0N",
		Name:      "plain session",
		UpdatedAt: now.Add(-1 * time.Hour),
	}, "the uniqueContentToken lives here")

	deps := findHost{stateDir: dir, sessionID: "02wMz5TxvEMoJEDTDGOTil"}
	b := marshalFind(t, deps, Request{Query: "uniqueContentToken"})
	env := decodeEnvelope(t, b)

	matches := matchesFromEnvelope(t, env)
	if len(matches) != 1 {
		t.Fatalf("expected 1 match, got %d: %v", len(matches), matches)
	}
	if matches[0]["transcript_ref"] != "local:02wMz5Txv5aIxgf9yVdd0N" {
		t.Errorf("expected 02wMz5Txv5aIxgf9yVdd0N match, got %v", matches[0]["transcript_ref"])
	}

	// Content match should have snippets.
	snips, ok := matches[0]["snippets"]
	if !ok || snips == nil {
		t.Error("content match should have snippets")
	}

	// scanned should be set (we opened at least one transcript).
	if _, ok := env["scanned"]; !ok {
		t.Error("envelope should have 'scanned' when a content scan ran")
	}

	// Now test a metadata-matching query.
	b2 := marshalFind(t, deps, Request{Query: "uniqueMetaToken"})
	env2 := decodeEnvelope(t, b2)
	matches2 := matchesFromEnvelope(t, env2)
	if len(matches2) != 1 {
		t.Fatalf("expected 1 meta match, got %d", len(matches2))
	}
	if matches2[0]["transcript_ref"] != "local:02wMz5Txv47YP64RR3B9YJ" {
		t.Errorf("expected 02wMz5Txv47YP64RR3B9YJ meta match, got %v", matches2[0]["transcript_ref"])
	}
}

// --- TestFind_ChildrenOf ---

// TestFind_ChildrenOf verifies that:
//   - find({children_of:"local:02wMz5Txv733WHFsVy66SR"}) returns exactly the two children
//   - children is metadata-only (no transcript files required for the parent or children)
//   - unrelated sessions are excluded
func TestFind_ChildrenOf(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	now := time.Now().UTC().Truncate(time.Second)

	// Parent: meta only, no transcript — proves the parent's transcript is never
	// opened to resolve its children.
	transcripttest.SaveSessionSpec(t, dir, transcripttest.SessionSpec{
		ID:        "02wMz5Txv733WHFsVy66SR",
		Name:      "the parent",
		UpdatedAt: now.Add(-4 * time.Hour),
	})

	// Two real children, each with a transcript so each is a read-able ref.
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{
		ID:              "02wMz5Txv8Vo4rqb3QYZuV",
		Name:            "first child",
		ParentSessionID: "02wMz5Txv733WHFsVy66SR",
		UpdatedAt:       now.Add(-3 * time.Hour),
	}, "first child work")
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{
		ID:              "02wMz5Txv9yYdSRJat13MZ",
		Name:            "second child",
		ParentSessionID: "02wMz5Txv733WHFsVy66SR",
		UpdatedAt:       now.Add(-2 * time.Hour),
	}, "second child work")

	// A child by metadata whose transcript was never flushed: not read-able, so
	// children_of must exclude it (the readable-only invariant applies to every mode).
	transcripttest.SaveSessionSpec(t, dir, transcripttest.SessionSpec{
		ID:              "02wMz5TxvBRJC3228LTWod",
		Name:            "unflushed child",
		ParentSessionID: "02wMz5Txv733WHFsVy66SR",
		UpdatedAt:       now.Add(-1 * time.Hour),
	})

	// Unrelated session (no parent).
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{
		ID:        "02wMz5TxvCu3kdckfnw0Gh",
		Name:      "unrelated",
		UpdatedAt: now,
	}, "unrelated work")

	deps := findHost{stateDir: dir, sessionID: "02wMz5TxvEMoJEDTDGOTil"}
	b := marshalFind(t, deps, Request{ChildrenOf: "local:02wMz5Txv733WHFsVy66SR"})
	env := decodeEnvelope(t, b)

	matches := matchesFromEnvelope(t, env)
	ids := map[string]bool{}
	for _, m := range matches {
		ref, _ := m["transcript_ref"].(string)
		ids[ref] = true
	}
	if !ids["local:02wMz5Txv8Vo4rqb3QYZuV"] || !ids["local:02wMz5Txv9yYdSRJat13MZ"] {
		t.Errorf("expected both readable children, got %v", ids)
	}
	if ids["local:02wMz5TxvBRJC3228LTWod"] {
		t.Errorf("02wMz5TxvBRJC3228LTWod has no transcript and must be excluded (readable-only): %v", ids)
	}
	if ids["local:02wMz5TxvCu3kdckfnw0Gh"] {
		t.Errorf("unrelated session must not appear: %v", ids)
	}
	if len(matches) != 2 {
		t.Fatalf("expected exactly 2 children, got %d: %v", len(matches), ids)
	}
}

// --- TestRead helpers ---

// writeMultiTurnSession writes a session transcript with nTurns alternating
// user/assistant turns, plus a SessionMeta. It is a helper for read tests.

func TestFind_ChildrenOf_ProjBucket(t *testing.T) {
	t.Parallel()
	stateHome := transcripttest.NewStateHome(t)
	currentBucket := transcripttest.NewBucketUnder(t, stateHome)
	siblingBucket := transcripttest.NewBucketUnder(t, stateHome)
	hash := filepath.Base(siblingBucket)
	now := time.Now().UTC().Truncate(time.Second)

	// Parent (meta only) + one readable child, both in the SIBLING bucket.
	transcripttest.SaveSessionSpec(t, siblingBucket, transcripttest.SessionSpec{ID: "02wMz5TxvIl3yzzcpdlu4x", Name: "sibling parent", UpdatedAt: now.Add(-time.Hour)})
	transcripttest.SeedSessionSpec(t, siblingBucket, transcripttest.SessionSpec{
		ID:              "02wMz5TxvKDoXaaLN6ENX1",
		Name:            "sibling child",
		ParentSessionID: "02wMz5TxvIl3yzzcpdlu4x",
		UpdatedAt:       now,
	}, "sibling child work")

	deps := findHost{stateDir: currentBucket, sessionID: "02wMz5TxvEMoJEDTDGOTil"}
	b := marshalFind(t, deps, Request{ChildrenOf: "proj:" + hash + ":02wMz5TxvIl3yzzcpdlu4x"})
	env := decodeEnvelope(t, b)

	matches := matchesFromEnvelope(t, env)
	if len(matches) != 1 {
		t.Fatalf("expected 1 sibling-project child, got %d", len(matches))
	}
	wantRef := "proj:" + hash + ":02wMz5TxvKDoXaaLN6ENX1"
	if ref, _ := matches[0]["transcript_ref"].(string); ref != wantRef {
		t.Errorf("child ref = %q, want %q", ref, wantRef)
	}
}

// TestFind_ChildrenOf_BareIDResolvesCrossBucket asserts that children_of with a
// bare session ID resolves the parent cross-bucket (mirroring Resolve's
// bare-ID semantics), not just the current bucket. A parent in a legacy-named
// sibling bucket and its child in the same legacy bucket must be found when
// children_of uses the parent's bare ID. Today parentBucketAndID returns
// currentStateDir for bare IDs, so the search is scoped to the current bucket
// and silently returns 0 matches — the wrong project.
func TestFind_ChildrenOf_BareIDResolvesCrossBucket(t *testing.T) {
	t.Parallel()
	stateHome := transcripttest.NewStateHome(t)
	currentBucket := transcripttest.NewBucketUnder(t, stateHome)
	legacyBucket := filepath.Join(stateHome, "evener", "projects", "0123456789abcdef")
	if err := os.MkdirAll(filepath.Join(legacyBucket, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	parentID := "02wMz5TxvIl3yzzcpdlu4x"
	childID := "02wMz5TxvKDoXaaLN6ENX1"

	// Parent + one readable child, both in the LEGACY bucket. The parent needs
	// a transcript file so parentBucketAndID's cross-bucket resolution (which
	// stats the parent transcript) can locate it in the legacy bucket.
	transcripttest.SeedSessionSpec(t, legacyBucket, transcripttest.SessionSpec{ID: parentID, Name: "legacy parent", UpdatedAt: now.Add(-time.Hour)}, "legacy parent work")
	transcripttest.SeedSessionSpec(t, legacyBucket, transcripttest.SessionSpec{
		ID:              childID,
		Name:            "legacy child",
		ParentSessionID: parentID,
		UpdatedAt:       now,
	}, "legacy child work")

	deps := findHost{stateDir: currentBucket, sessionID: "02wMz5TxvEMoJEDTDGOTil"}
	b := marshalFind(t, deps, Request{ChildrenOf: parentID})
	env := decodeEnvelope(t, b)

	// Handle nil matches (the RED state: 0 matches found in the current bucket).
	var matches []map[string]any
	if raw, ok := env["matches"]; ok {
		if ifaces, ok := raw.([]any); ok {
			for _, v := range ifaces {
				if m, ok := v.(map[string]any); ok {
					matches = append(matches, m)
				}
			}
		}
	}

	if len(matches) != 1 {
		t.Fatalf("expected 1 child in legacy bucket via bare-ID children_of, got %d", len(matches))
	}
	if title, _ := matches[0]["title"].(string); title != "legacy child" {
		t.Errorf("child title = %q, want %q", title, "legacy child")
	}
}

func TestFormatSessionFindings_Details(t *testing.T) {
	t.Parallel()

	t.Run("full record with parent, project, snippets, scan-truncated", func(t *testing.T) {
		t.Parallel()
		scanned := 3
		truncated := true
		env := Envelope{
			ScopeApplied:  scopeAllProjects,
			Scanned:       &scanned,
			ScanTruncated: &truncated,
			Matches: []SessionRecord{{
				TranscriptRef: "local:abc",
				Kind:          KindSubagent,
				Title:         "A task",
				UpdatedAt:     time.Unix(1000, 0).UTC(),
				ApproxTurns:   7,
				ParentRef:     "local:parent",
				Project:       "proj",
				IsCurrent:     true,
				Snippets:      []Snippet{{Seq: 4, Role: "assistant", Snippet: "hello needle"}},
			}},
		}
		got := FormatFindings(env)
		for _, want := range []string{
			"1. local:abc — A task",
			"project proj",
			"· current",
			"parent: local:parent",
			"seq 4 (assistant): hello needle",
			"1 match ",
			"scanned 3",
			"scan truncated",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("findings missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("plural footer", func(t *testing.T) {
		t.Parallel()
		env := Envelope{
			ScopeApplied: scopeCurrentProject,
			Matches: []SessionRecord{
				{TranscriptRef: "a", Kind: KindRoot, UpdatedAt: time.Unix(0, 0).UTC()},
				{TranscriptRef: "b", Kind: KindRoot, UpdatedAt: time.Unix(0, 0).UTC()},
			},
		}
		if got := FormatFindings(env); !strings.Contains(got, "2 matches") {
			t.Fatalf("expected plural footer, got %q", got)
		}
	})
}

func TestFindBuckets(t *testing.T) {
	t.Parallel()

	t.Run("non-all scope is current project", func(t *testing.T) {
		t.Parallel()
		buckets, scope, _ := findBuckets("/state/dir", scopeCurrentProject)
		if scope != scopeCurrentProject || len(buckets) != 1 || buckets[0] != "/state/dir" {
			t.Fatalf("got buckets=%v scope=%q", buckets, scope)
		}
	})

	t.Run("all-projects under flat dir degrades to current", func(t *testing.T) {
		t.Parallel()
		buckets, scope, _ := findBuckets(t.TempDir(), scopeAllProjects)
		if scope != scopeCurrentProject || len(buckets) != 1 {
			t.Fatalf("got buckets=%v scope=%q", buckets, scope)
		}
	})

	t.Run("all-projects returns sibling project buckets", func(t *testing.T) {
		t.Parallel()
		projects := filepath.Join(t.TempDir(), "evener", "projects")
		current := filepath.Join(projects, "project-a-0123456789")
		sibling := filepath.Join(projects, "project-b-0123456789")
		for _, d := range []string{current, sibling} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		buckets, scope, _ := findBuckets(current, scopeAllProjects)
		if scope != scopeAllProjects || len(buckets) != 2 {
			t.Fatalf("got buckets=%v scope=%q, want 2 buckets and all_projects", buckets, scope)
		}
	})
}

func TestClampFindLimit(t *testing.T) {
	t.Parallel()
	if got := clampFindLimit(0); got != findLimitDefault {
		t.Fatalf("zero => %d, want %d", got, findLimitDefault)
	}
	if got := clampFindLimit(findLimitMax + 100); got != findLimitMax {
		t.Fatalf("over => %d, want max", got)
	}
	if got := clampFindLimit(7); got != 7 {
		t.Fatalf("mid => %d, want 7", got)
	}
}

func TestSessionKind(t *testing.T) {
	t.Parallel()
	if got := sessionKind(schema.SessionMeta{IsSubagent: true}); got != KindSubagent {
		t.Fatalf("subagent => %q", got)
	}
	if got := sessionKind(schema.SessionMeta{ParentSessionID: "p"}); got != KindFork {
		t.Fatalf("fork(parent) => %q", got)
	}
	if got := sessionKind(schema.SessionMeta{DivergenceTurn: 3}); got != KindFork {
		t.Fatalf("fork(divergence) => %q", got)
	}
	if got := sessionKind(schema.SessionMeta{}); got != KindRoot {
		t.Fatalf("root => %q", got)
	}
}

func TestProjectName(t *testing.T) {
	t.Parallel()
	m := schema.SessionMeta{}
	m.EnvInfo.GitOriginURL = "git@github.com:owner/evener.git"
	if got := projectName(m); got != "evener" {
		t.Fatalf("origin => %q", got)
	}
	mSlash := schema.SessionMeta{}
	mSlash.EnvInfo.GitOriginURL = "https://github.com/owner/repo/"
	if got := projectName(mSlash); got != "repo" {
		t.Fatalf("trailing-slash origin => %q", got)
	}
	m2 := schema.SessionMeta{}
	m2.EnvInfo.WorkingDir = "/home/jesse/git/thing"
	if got := projectName(m2); got != "thing" {
		t.Fatalf("workdir => %q", got)
	}
	if got := projectName(schema.SessionMeta{}); got != "" {
		t.Fatalf("empty => %q", got)
	}
}

func TestTurnRoleLabel(t *testing.T) {
	t.Parallel()
	cases := map[schema.TurnKind]string{
		schema.TurnUserInput:   "user",
		schema.TurnAssistant:   "assistant",
		schema.TurnToolResults: "tool_result",
		schema.TurnTool:        "tool_result",
		schema.TurnSteering:    "steering",
		schema.TurnSummary:     "summary",
		schema.TurnCheckpoint:  "checkpoint",
		schema.TurnSystem:      "system",
		schema.TurnKind("XyZ"): "xyz",
	}
	for kind, want := range cases {
		if got := turnRoleLabel(kind); got != want {
			t.Errorf("turnRoleLabel(%q) = %q, want %q", kind, got, want)
		}
	}
}

func TestRawEntryText(t *testing.T) {
	t.Parallel()
	msg := llm.Assistant("assistant says")
	msg.Content = append(msg.Content,
		llm.ContentPart{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "thinks"}},
		llm.ContentPart{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{Name: "grep", Arguments: json.RawMessage(`{"pattern":"needle"}`)}},
		llm.ContentPart{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{Content: "result body"}},
	)
	turn := schema.NewTurn(schema.TurnAssistant, msg)
	got := rawEntryText(turn)
	for _, want := range []string{"assistant says", "thinks", "grep", "needle", "result body"} {
		if !strings.Contains(got, want) {
			t.Errorf("rawEntryText missing %q in %q", want, got)
		}
	}
}

func TestMakeSnippet(t *testing.T) {
	t.Parallel()

	t.Run("centers on match with ellipses", func(t *testing.T) {
		t.Parallel()
		text := strings.Repeat("a ", 100) + "NEEDLE " + strings.Repeat("b ", 100)
		got := makeSnippet(text, "needle", 40)
		if !strings.Contains(strings.ToLower(got), "needle") {
			t.Fatalf("snippet missing needle: %q", got)
		}
		if !strings.HasPrefix(got, "…") || !strings.HasSuffix(got, "…") {
			t.Fatalf("expected clipping ellipses on both ends: %q", got)
		}
	})

	t.Run("query not found returns leading width", func(t *testing.T) {
		t.Parallel()
		got := makeSnippet("hello world here", "absent", 5)
		if !strings.HasPrefix(got, "hello") {
			t.Fatalf("got %q, want leading %q", got, "hello")
		}
	})

	t.Run("match near start no leading ellipsis", func(t *testing.T) {
		t.Parallel()
		got := makeSnippet("NEEDLE at the very start of text", "needle", 40)
		if strings.HasPrefix(got, "…") {
			t.Fatalf("did not expect leading ellipsis: %q", got)
		}
	})
}

// TestFind_ProjectName_ManagedLaneNeedsParentNamingItsProject pins the
// admissibility rule for row-specific evidence in the direction that must NOT
// tighten: a parent row that positively identifies a managed lane's project
// still names it.
//
// The rule itself — a parent that records no project is not a match for a lane
// that records one — is refuted as a defect for the reviewer's construction: a
// row in bucket A recording a managed lane of project B already fails
// admissible() there, because B differs from A's own project ID and a foreign
// project requires positive evidence naming it. The strict form is kept anyway,
// because it states the rule where the parent is read rather than relying on a
// different guard to cover it.

const (
	cleanBreakProjectID = "Users-jesse-evener-0123456789"
	cleanBreakSessionID = "02wMz5TxvEMoJEDTDGOTil"
)

// bucketDirForProject returns the state directory the runtime derives for a
// resolved project under stateHome. It mirrors the root package's
// RuntimeDirForProjectWithStateHome so tests can place a bucket where the
// search finds it without importing the root package.
func bucketDirForProject(stateHome string, project identifier.Project) (string, error) {
	root, err := userdirs.StateRoot(stateHome, userdirs.HomeDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "projects", project.ID), nil
}

// findHost carries what a stored search needs from its caller: the state
// directory holding the buckets, the live session's ID ("" when no live
// session is in play) and the live session's in-memory metadata.
type findHost struct {
	stateDir    string
	sessionID   string
	currentMeta func() schema.SessionMeta
}

func (h findHost) find(ctx context.Context, req Request) (Envelope, error) {
	return Find(ctx, h.stateDir, h.sessionID, h.currentMeta, req)
}

// tempDirUnder makes a uniquely named directory under a canonical temp root,
// so paths a test records exist behind no host symlink.
func tempDirUnder(t testing.TB, pattern string) string {
	t.Helper()
	dir, err := os.MkdirTemp(testfs.CanonicalTempDir(t), pattern)
	if err != nil {
		t.Fatalf("MkdirTemp %s: %v", pattern, err)
	}
	return dir
}

func TestTranscriptRef_RejectsMalformed(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{"", "01JABC", "local:", "local:../etc", "proj:onlyonepart", "weird:01J"} {
		if _, _, err := DecodeRef(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}

// findOne runs the search and returns the envelope, failing the test on error.
func findOne(t *testing.T, deps findHost, req Request) Envelope {
	t.Helper()
	env, err := deps.find(context.Background(), req)
	if err != nil {
		t.Fatalf("find %+v: %v", req, err)
	}
	return env
}

// TestFind_MetadataHitOnIDHasNoSnippet pins that a metadata match on the
// session ID alone yields no snippet: the title branch uses the name field (not
// SessionDisplayName, which falls back to the ID) and the prompt branch needs a
// prompt, so an ID-only hit stays context-free rather than mislabelling the ID
// as a title.
func TestFind_MetadataHitOnIDHasNoSnippet(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	now := time.Now().UTC().Truncate(time.Second)
	id := identifier.MustNewSessionID()
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{ID: id, UpdatedAt: now}, "unrelated body")
	env := findOne(t, findHost{stateDir: dir}, Request{Query: id})
	if len(env.Matches) != 1 {
		t.Fatalf("matches = %d, want 1", len(env.Matches))
	}
	if snips := env.Matches[0].Snippets; len(snips) != 0 {
		t.Fatalf("id-only metadata hit snippets = %v, want none", snips)
	}
}

// TestFind_MetadataHitHasPromptSnippet pins the ranked-evidence fix for a
// metadata-only match: instead of a context-free record, a prompt/title match
// carries a bounded snippet so two sessions that share a long prompt are told
// apart.
func TestFind_MetadataHitHasPromptSnippet(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	now := time.Now().UTC().Truncate(time.Second)
	id := identifier.MustNewSessionID()
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{
		ID:             id,
		Name:           "mux session",
		OriginalPrompt: "summarize the mux provider comparison",
		UpdatedAt:      now,
	}, "unrelated body")

	env := findOne(t, findHost{stateDir: dir}, Request{Query: "mux"})
	if len(env.Matches) != 1 {
		t.Fatalf("matches = %d, want 1", len(env.Matches))
	}
	snips := env.Matches[0].Snippets
	if len(snips) != 1 {
		t.Fatalf("metadata hit snippets = %v, want one prompt snippet", snips)
	}
	if snips[0].Role != "user" {
		t.Fatalf("metadata snippet role = %q, want user", snips[0].Role)
	}
	if snips[0].Seq != metadataSnippetSeq {
		t.Fatalf("metadata snippet seq = %d, want the sentinel %d (not a turn address)", snips[0].Seq, metadataSnippetSeq)
	}
	if !strings.Contains(snips[0].Snippet, "mux") {
		t.Fatalf("metadata snippet = %q, want the prompt text", snips[0].Snippet)
	}
}

// TestFind_ContentSnippetsRankedByRole pins the per-session snippet ranking: a
// user match outranks an assistant match even when the assistant match sits at
// an earlier sequence, with sequence as the tie-break.
func TestFind_ContentSnippetsRankedByRole(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	now := time.Now().UTC().Truncate(time.Second)
	id := identifier.MustNewSessionID()
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: id, CreatedAt: now},
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("needle spoken by assistant")),
		schema.NewTurn(schema.TurnUserInput, llm.User("needle asked by user")),
	)
	transcripttest.SaveSessionSpec(t, dir, transcripttest.SessionSpec{ID: id, Name: "ranked", UpdatedAt: now})

	env := findOne(t, findHost{stateDir: dir}, Request{Query: "needle"})
	if len(env.Matches) != 1 {
		t.Fatalf("matches = %d, want 1", len(env.Matches))
	}
	snips := env.Matches[0].Snippets
	if len(snips) != 2 {
		t.Fatalf("snippets = %v, want two matches", snips)
	}
	if snips[0].Role != "user" {
		t.Fatalf("first snippet role = %q, want user ranked ahead of assistant", snips[0].Role)
	}
	if snips[0].Seq <= snips[1].Seq {
		t.Fatalf("snippet order %v is still seq order, not role-ranked", snips)
	}
}

// cancelAfterErrChecks is a context that reports cancellation from its nth
// Err call on, so a test can cancel at a precise point inside a call.
type cancelAfterErrChecks struct {
	context.Context
	remaining int
}

func (c *cancelAfterErrChecks) Err() error {
	if c.remaining > 0 {
		c.remaining--
		return nil
	}
	return context.Canceled
}

// A cancellation that lands while the only candidate's transcript is being
// read fails the call instead of returning the empty result as complete.
func TestFindSessionTranscriptsCancelDuringLastCandidateRead(t *testing.T) {
	dir := transcripttest.NewBucket(t)
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{ID: sessionID}, "semantic turn")
	deps := findHost{stateDir: dir, sessionID: sessionID}

	// The scan loop's own check passes; the transcript read then sees the cancel.
	ctx := &cancelAfterErrChecks{Context: t.Context(), remaining: 1}
	if _, err := deps.find(ctx, Request{Query: "semantic"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("find error = %v, want context.Canceled", err)
	}
}

func findRefs(t *testing.T, deps findHost, req Request) []string {
	t.Helper()
	var refs []string
	for _, m := range matchesFromEnvelope(t, decodeEnvelope(t, marshalFind(t, deps, req))) {
		ref, _ := m["transcript_ref"].(string)
		refs = append(refs, ref)
	}
	return refs
}

func TestFindOrdersNewestFirstWithIDTieBreakAndTheCurrentSessionLast(t *testing.T) {
	dir := transcripttest.NewBucket(t)
	now := time.Now().UTC().Truncate(time.Second)
	const (
		oldest  = "02wMz5Txv1C3Hut0M8GCeB"
		current = "02wMz5TxvEMoJEDTDGOTil"
	)
	tied := []string{identifier.MustNewSessionID(), identifier.MustNewSessionID()}
	slices.Sort(tied)
	tieLow, tieHigh := tied[0], tied[1]
	for _, spec := range []transcripttest.SessionSpec{
		{ID: oldest, UpdatedAt: now.Add(-2 * time.Hour)},
		{ID: tieHigh, UpdatedAt: now.Add(-time.Hour)},
		{ID: tieLow, UpdatedAt: now.Add(-time.Hour)},
		{ID: current, UpdatedAt: now},
	} {
		transcripttest.SeedSessionSpec(t, dir, spec, "text")
	}
	deps := findHost{stateDir: dir, sessionID: current}
	want := []string{"local:" + tieLow, "local:" + tieHigh, "local:" + oldest, "local:" + current}

	if got := findRefs(t, deps, Request{}); !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
	// The limit keeps the first matches of that order, so the current session
	// is the first one cut.
	if got := findRefs(t, deps, Request{Limit: 3}); !slices.Equal(got, want[:3]) {
		t.Fatalf("limited order = %v, want %v", got, want[:3])
	}
}

func TestFindFlagsAScanThatHitItsTranscriptBudget(t *testing.T) {
	dir := transcripttest.NewBucket(t)
	spec := transcripttest.SessionSpec{ID: "02wMz5Txv1C3Hut0M8GCeB", UpdatedAt: time.Now().UTC()}
	transcripttest.SeedSessionSpec(t, dir, spec, "needle in the transcript")
	c := findCandidate{meta: schema.SessionMeta{ID: spec.ID}, bucketDir: dir}

	scanned, truncated := maxContentScan, false
	if snips, ok := matchCandidate(context.Background(), c, "needle", "needle", &scanned, &truncated); ok || len(snips) != 0 || !truncated {
		t.Fatalf("scan past the budget = %v %v truncated=%v, want no match and a truncation flag", snips, ok, truncated)
	}
	scanned, truncated = 0, false
	if snips, ok := matchCandidate(context.Background(), c, "needle", "needle", &scanned, &truncated); !ok || len(snips) == 0 || truncated || scanned != 1 {
		t.Fatalf("scan within the budget = %v %v truncated=%v scanned=%d, want a match that spent one scan", snips, ok, truncated, scanned)
	}
	scanned, truncated = 0, false
	if snips, ok := matchCandidate(context.Background(), c, "absent", "absent", &scanned, &truncated); ok || len(snips) != 0 || scanned != 1 {
		t.Fatalf("scan without a match = %v %v scanned=%d", snips, ok, scanned)
	}
	// A candidate whose transcript is missing costs no scan budget.
	scanned, truncated = 0, false
	missing := findCandidate{meta: schema.SessionMeta{ID: "02wMz5Txv2enqVTitaig6F"}, bucketDir: dir}
	if _, ok := matchCandidate(context.Background(), missing, "needle", "needle", &scanned, &truncated); ok || scanned != 0 {
		t.Fatalf("missing transcript matched=%v scanned=%d, want no match and no scan spent", ok, scanned)
	}
}

func TestCollectCandidatesSkipsBucketsItCannotList(t *testing.T) {
	root := t.TempDir()
	good := filepath.Join(root, "good")
	transcripttest.SeedSessionSpec(t, good, transcripttest.SessionSpec{ID: "02wMz5Txv1C3Hut0M8GCeB", UpdatedAt: time.Now().UTC()}, "text")
	// A sessions "directory" that is a file cannot be listed.
	unlistable := filepath.Join(root, "unlistable")
	if err := os.MkdirAll(unlistable, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(schema.SessionsDir(unlistable), []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}

	candidates, metas := collectCandidates([]string{unlistable, good}, good)
	if len(candidates) != 1 || candidates[0].bucketDir != good {
		t.Fatalf("candidates = %#v, want only the listable bucket's session", candidates)
	}
	if _, ok := metas[unlistable]; ok {
		t.Fatalf("bucket metas include the unlistable bucket: %v", metas)
	}
}

func TestFindBucketsFallsBackToTheCurrentProjectWhenEnumerationFails(t *testing.T) {
	current := filepath.Join(t.TempDir(), "home", "evener", "projects", "current-abcdefghij")
	for _, tc := range []struct {
		name      string
		enumerate func(string) ([]string, error)
	}{
		{"enumeration error", func(string) ([]string, error) { return nil, errors.New("enumerate") }},
		{"no sibling buckets", func(string) ([]string, error) { return nil, nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buckets, scope, err := findBucketsWithEnumerate(current, scopeAllProjects, tc.enumerate)
			if err != nil || !slices.Equal(buckets, []string{current}) || scope != scopeCurrentProject {
				t.Fatalf("buckets = %v scope = %q err = %v, want the current bucket alone", buckets, scope, err)
			}
		})
	}

	_, _, err := findBucketsWithEnumerate(current, scopeAllProjects, func(string) ([]string, error) { return nil, errSymlinkedLayoutPrefix })
	if !errors.Is(err, errSymlinkedLayoutPrefix) {
		t.Fatalf("a symlinked layout prefix returned %v, want it surfaced", err)
	}
}

func TestMetaMatchesEveryIdentifyingField(t *testing.T) {
	m := schema.SessionMeta{
		ID: "idfield", Name: "namefield", OriginalPrompt: "promptfield", Model: "modelfield",
		ProfileID: "profilefield", ParentSessionID: "parentfield",
		EnvInfo: schema.EnvironmentInfo{WorkingDir: "/work/dirfield"},
	}
	for _, needle := range []string{"idfield", "namefield", "promptfield", "modelfield", "profilefield", "parentfield", "dirfield"} {
		if !metaMatches(m, needle) {
			t.Errorf("metaMatches(%q) = false", needle)
		}
	}
	if metaMatches(m, "absent") {
		t.Error("metaMatches matched a needle no field holds")
	}
}

func TestTranscriptRef_RoundTrip(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		ref        string
		wantBucket string
		wantID     string
	}{
		{name: "local", ref: bucketref.RefFor("", "01JABC"), wantBucket: "", wantID: "01JABC"},
		{name: "cross-bucket", ref: bucketref.RefFor("myproj-a1b2c3d4e5", "01JABC"), wantBucket: "myproj-a1b2c3d4e5", wantID: "01JABC"},
		{name: "legacy cross-bucket", ref: "proj:a1b2c3d4e5f60718:01JABC", wantBucket: "a1b2c3d4e5f60718", wantID: "01JABC"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			switch tc.name {
			case "local":
				if tc.ref != "local:01JABC" {
					t.Fatalf("got %q", tc.ref)
				}
			case "cross-bucket":
				if tc.ref != "proj:myproj-a1b2c3d4e5:01JABC" {
					t.Fatalf("got %q", tc.ref)
				}
			}
			bucket, id, err := DecodeRef(tc.ref)
			if err != nil || bucket != tc.wantBucket || id != tc.wantID {
				t.Fatalf("DecodeRef(%q) = (%q, %q, %v), want (%q, %q, nil)", tc.ref, bucket, id, err, tc.wantBucket, tc.wantID)
			}
		})
	}
}
