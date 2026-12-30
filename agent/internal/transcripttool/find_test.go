package transcripttool

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/transcriptsearch"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"

	"primeradiant.com/evener/identifier"
)

// The tests in this file cover the find_session_transcripts tool's argument
// surface and registration; the search itself is tested in
// internal/transcriptsearch.

func TestFind_CurrentSessionUsesLiveTurnCount(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	id := identifier.MustNewSessionID()
	at := time.Unix(1700000000, 0).UTC()
	// Disk metadata can lag the current session until the turn finishes.
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{ID: id, UpdatedAt: at, TurnCount: 0}, "hello world")
	deps := &Sources{
		StateDir:  dir,
		SessionID: id,
		CurrentMeta: func() schema.SessionMeta {
			return schema.SessionMeta{ID: id, UpdatedAt: at, TurnCount: 7}
		},
	}
	for _, args := range []map[string]any{{}, {"min_turns": float64(7)}} {
		matches := matchesFromEnvelope(t, decodeEnvelope(t, marshalFind(t, deps, args)))
		if len(matches) != 1 || matches[0]["transcript_ref"] != bucketref.RefFor("", id) || matches[0]["is_current"] != true || matches[0]["approx_turns"] != float64(7) {
			t.Fatalf("find %v = %v, want current session %s with 7 live turns", args, matches, id)
		}
	}
}

func TestFind_AllProjectsLimit(t *testing.T) {
	t.Parallel()
	home := transcripttest.NewStateHome(t)
	local := transcripttest.NewBucketUnder(t, home)
	sibling := transcripttest.NewBucketUnder(t, home)
	at := time.Unix(1700000000, 0).UTC()
	newest := identifier.MustNewSessionID()
	transcripttest.SeedSessionSpec(t, local, transcripttest.SessionSpec{ID: identifier.MustNewSessionID(), UpdatedAt: at}, "older")
	transcripttest.SeedSessionSpec(t, sibling, transcripttest.SessionSpec{ID: newest, UpdatedAt: at.Add(time.Hour)}, "newer")

	matches := findOne(t, &Sources{StateDir: local}, map[string]any{"scope": "all_projects", "limit": float64(1)}).Matches
	if want := bucketref.RefFor(filepath.Base(sibling), newest); len(matches) != 1 || matches[0].TranscriptRef != want {
		t.Fatalf("matches = %+v, want only %s", matches, want)
	}
}

// TestFind_TimeBoundsInclusive pins that updated_after/updated_before are
// inclusive at the boundary and that fractional-second (RFC3339Nano)
// timestamps parse instead of erroring.
func TestFind_TimeBoundsInclusive(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	at := time.Now().UTC().Truncate(time.Second)
	id := identifier.MustNewSessionID()
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{ID: id, Name: "at", UpdatedAt: at, TurnCount: 3}, "body")
	deps := &Sources{StateDir: dir}
	stamp := at.Format(time.RFC3339)
	for _, args := range []map[string]any{
		{"updated_after": stamp, "updated_before": stamp},
		{"updated_after": stamp},
		{"updated_before": stamp},
	} {
		if got := findRefSet(t, deps, args); len(got) != 1 || !got[bucketref.RefFor("", id)] {
			t.Fatalf("bounds %v refs = %v, want the session updated exactly at the bound", args, got)
		}
	}
	// A fractional-second bound strictly after the session excludes it, proving
	// RFC3339Nano parsing accepts the fractional form rather than erroring.
	frac := at.Add(500 * time.Millisecond).Format(time.RFC3339Nano)
	if got := findRefSet(t, deps, map[string]any{"updated_after": frac}); len(got) != 0 {
		t.Fatalf("updated_after=%s refs = %v, want none (session is older)", frac, got)
	}
}

// TestFind_FilterValidation rejects invalid filter combinations and values
// rather than silently ignoring them.
func TestFind_FilterValidation(t *testing.T) {
	t.Parallel()
	deps := &Sources{StateDir: transcripttest.NewBucket(t)}
	cases := []struct {
		name string
		args map[string]any
	}{
		{"min_turns over max_turns", map[string]any{"min_turns": float64(5), "max_turns": float64(2)}},
		{"updated_after after updated_before", map[string]any{"updated_after": "2026-06-07T00:00:00Z", "updated_before": "2026-06-01T00:00:00Z"}},
		{"unknown kind", map[string]any{"kind": "bogus"}},
		{"unparsable timestamp", map[string]any{"updated_after": "not-a-time"}},
		{"non-integral min_turns", map[string]any{"min_turns": float64(5.9)}},
		{"non-integral max_turns", map[string]any{"max_turns": float64(2.5)}},
		{"negative min_turns", map[string]any{"min_turns": float64(-1)}},
		{"overflowing max_turns", map[string]any{"max_turns": 1e100}},
		{"wrong-typed has_children", map[string]any{"has_children": "true"}},
		{"wrong-typed min_turns", map[string]any{"min_turns": "5"}},
		{"wrong-typed kind", map[string]any{"kind": float64(123)}},
		{"wrong-typed updated_after", map[string]any{"updated_after": float64(1)}},
	}
	for _, c := range cases {
		if _, err := execFindSessionTranscripts(context.Background(), deps, c.args); err == nil || !strings.Contains(err.Error(), "invalid_request") {
			t.Fatalf("%s: err = %v, want invalid_request", c.name, err)
		}
	}
}

// A find_session_transcripts call whose context is cancelled stops its content
// scan instead of opening transcripts for the remaining candidates.
func TestFindSessionTranscriptsToolHonorsCancelledContext(t *testing.T) {
	dir := transcripttest.NewBucket(t)
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{ID: sessionID}, "semantic turn")
	registered := findSessionTranscriptsTool(&Sources{StateDir: dir, SessionID: sessionID})
	args := map[string]any{"query": "semantic"}

	if _, err := registered.Exec(t.Context(), nil, args); err != nil {
		t.Fatalf("uncancelled find: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := registered.Exec(ctx, nil, args); !errors.Is(err, context.Canceled) {
		t.Fatalf("Exec error = %v, want context.Canceled", err)
	}
}

func TestFindSessionTranscriptsRejectsAMalformedChildrenRef(t *testing.T) {
	dir := transcripttest.NewBucket(t)
	registered := findSessionTranscriptsTool(&Sources{StateDir: dir, SessionID: "02wMz5Txv1C3Hut0M8GCeB"})
	if _, err := registered.Exec(context.Background(), nil, map[string]any{"children_of": "local:bad/path"}); err == nil {
		t.Fatal("a malformed children_of ref was accepted")
	}
}

func findOne(t *testing.T, deps *Sources, args map[string]any) transcriptsearch.Envelope {
	t.Helper()
	env, err := execFindSessionTranscripts(context.Background(), deps, args)
	if err != nil {
		t.Fatalf("find %v: %v", args, err)
	}
	return env
}

// findRefSet returns the transcript_ref values of a find envelope as a set.
func findRefSet(t *testing.T, deps *Sources, args map[string]any) map[string]bool {
	t.Helper()
	set := map[string]bool{}
	for _, m := range findOne(t, deps, args).Matches {
		set[m.TranscriptRef] = true
	}
	return set
}

// marshalFind returns the search envelope before model-facing formatting.
func marshalFind(t *testing.T, deps *Sources, args map[string]any) []byte {
	t.Helper()
	b, err := json.Marshal(findOne(t, deps, args))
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

// TestFind_MetadataFilters covers the typed metadata-only filters: kind,
// has_children, min_turns/max_turns, and updated_after. Each filter is applied
// before any transcript is opened, so it composes with the catalog and the
// content-search path alike.
func TestFind_MetadataFilters(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	now := time.Now().UTC().Truncate(time.Second)
	rootID := identifier.MustNewSessionID()
	childID := identifier.MustNewSessionID()
	forkID := identifier.MustNewSessionID()
	loneID := identifier.MustNewSessionID()

	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{ID: rootID, Name: "root", UpdatedAt: now.Add(-4 * time.Hour), TurnCount: 30}, "root body")
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{ID: childID, Name: "child", IsSubagent: true, ParentSessionID: rootID, UpdatedAt: now.Add(-3 * time.Hour), TurnCount: 5}, "child body")
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{ID: forkID, Name: "fork", ParentSessionID: rootID, DivergenceTurn: 1, UpdatedAt: now.Add(-2 * time.Hour), TurnCount: 12}, "fork body")
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{ID: loneID, Name: "lone", UpdatedAt: now.Add(-1 * time.Hour), TurnCount: 20}, "lone body")

	deps := &Sources{StateDir: dir}

	if got := findRefSet(t, deps, map[string]any{"kind": "root"}); len(got) != 2 || !got[bucketref.RefFor("", rootID)] || !got[bucketref.RefFor("", loneID)] {
		t.Fatalf("kind=root refs = %v, want root+lone", got)
	}
	if got := findRefSet(t, deps, map[string]any{"kind": "subagent"}); len(got) != 1 || !got[bucketref.RefFor("", childID)] {
		t.Fatalf("kind=subagent refs = %v, want only child", got)
	}
	if got := findRefSet(t, deps, map[string]any{"kind": "fork"}); len(got) != 1 || !got[bucketref.RefFor("", forkID)] {
		t.Fatalf("kind=fork refs = %v, want only fork", got)
	}
	if got := findRefSet(t, deps, map[string]any{"has_children": true}); len(got) != 1 || !got[bucketref.RefFor("", rootID)] {
		t.Fatalf("has_children=true refs = %v, want only root", got)
	}
	if got := findRefSet(t, deps, map[string]any{"has_children": false}); len(got) != 3 || got[bucketref.RefFor("", rootID)] {
		t.Fatalf("has_children=false refs = %v, want child/fork/lone", got)
	}
	if got := findRefSet(t, deps, map[string]any{"min_turns": float64(15)}); len(got) != 2 || !got[bucketref.RefFor("", rootID)] || !got[bucketref.RefFor("", loneID)] {
		t.Fatalf("min_turns=15 refs = %v, want root+lone", got)
	}
	if got := findRefSet(t, deps, map[string]any{"max_turns": float64(10)}); len(got) != 1 || !got[bucketref.RefFor("", childID)] {
		t.Fatalf("max_turns=10 refs = %v, want only child", got)
	}
	after := now.Add(-150 * time.Minute).Format(time.RFC3339)
	if got := findRefSet(t, deps, map[string]any{"updated_after": after}); len(got) != 2 || !got[bucketref.RefFor("", forkID)] || !got[bucketref.RefFor("", loneID)] {
		t.Fatalf("updated_after=%s refs = %v, want fork+lone", after, got)
	}
	before := now.Add(-150 * time.Minute).Format(time.RFC3339)
	if got := findRefSet(t, deps, map[string]any{"updated_before": before}); len(got) != 2 || !got[bucketref.RefFor("", rootID)] || !got[bucketref.RefFor("", childID)] {
		t.Fatalf("updated_before=%s refs = %v, want root+child", before, got)
	}

	// A content query must respect the same filters: kind=root drops the
	// subagent even though its body matches.
	if got := findRefSet(t, deps, map[string]any{"query": "body", "kind": "root"}); len(got) != 2 || !got[bucketref.RefFor("", rootID)] || !got[bucketref.RefFor("", loneID)] {
		t.Fatalf("query+kind=root refs = %v, want root+lone", got)
	}
}

// TestFind_ChildrenOfComposesWithFilters pins that the metadata filters apply
// under children_of (which is a filter, not a separate mode) and that invalid
// filters are still rejected there.
func TestFind_ChildrenOfComposesWithFilters(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	now := time.Now().UTC().Truncate(time.Second)
	rootID := identifier.MustNewSessionID()
	subID := identifier.MustNewSessionID()
	forkID := identifier.MustNewSessionID()
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{ID: rootID, Name: "root", UpdatedAt: now.Add(-3 * time.Hour), TurnCount: 10}, "root body")
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{ID: subID, Name: "sub", IsSubagent: true, ParentSessionID: rootID, UpdatedAt: now.Add(-2 * time.Hour), TurnCount: 4}, "sub body")
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{ID: forkID, Name: "fork", ParentSessionID: rootID, DivergenceTurn: 1, UpdatedAt: now.Add(-1 * time.Hour), TurnCount: 40}, "fork body")
	deps := &Sources{StateDir: dir}
	rootRef := bucketref.RefFor("", rootID)

	if got := findRefSet(t, deps, map[string]any{"children_of": rootRef}); len(got) != 2 {
		t.Fatalf("children_of refs = %v, want sub+fork", got)
	}
	if got := findRefSet(t, deps, map[string]any{"children_of": rootRef, "kind": "subagent"}); len(got) != 1 || !got[bucketref.RefFor("", subID)] {
		t.Fatalf("children_of+kind=subagent refs = %v, want only sub", got)
	}
	if got := findRefSet(t, deps, map[string]any{"children_of": rootRef, "min_turns": float64(20)}); len(got) != 1 || !got[bucketref.RefFor("", forkID)] {
		t.Fatalf("children_of+min_turns refs = %v, want only fork", got)
	}
	if _, err := execFindSessionTranscripts(context.Background(), deps, map[string]any{"children_of": rootRef, "kind": "bogus"}); err == nil || !strings.Contains(err.Error(), "invalid_request") {
		t.Fatalf("children_of+bogus kind err = %v, want invalid_request", err)
	}
}
func TestW2Tail_FindSessionTranscriptsTool_Exec(t *testing.T) {
	t.Parallel()
	deps := &Sources{StateDir: t.TempDir(), SessionID: "sess-x"}
	tl := findSessionTranscriptsTool(deps)

	// A successful empty catalog still produces a result.
	out, err := tl.Exec(context.Background(), execenv.NewLocalExecutionEnvironment(t.TempDir()), map[string]any{})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	s, ok := out.(string)
	if !ok || strings.TrimSpace(s) == "" || s != transcriptsearch.FormatFindings(transcriptsearch.Envelope{ScopeApplied: "current_project"}) {
		t.Fatalf("Exec output = %#v", out)
	}

	// An unresolvable children_of ref surfaces an error through the wrapper.
	if _, err := tl.Exec(context.Background(), execenv.NewLocalExecutionEnvironment(t.TempDir()), map[string]any{
		"children_of": "local:bad/id",
	}); err == nil {
		t.Fatalf("expected error for bad children_of ref")
	}
}
