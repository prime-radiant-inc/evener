package transcripttool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptsearch"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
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

// TestReadMarkdownTranscript_LegacyBucketBareIDOmitsEmptyTranscriptRef asserts
// that a markdown read_transcript against a legacy-bucket bare session ID
// (whose refFor returns "") does NOT emit "transcript_ref": "" in the JSON
// envelope. The field must be absent (omitempty), not present-but-empty — a
// model reusing an empty transcript_ref would silently read the CURRENT
// session via transcriptsearch.Resolve.
func TestReadMarkdownTranscript_LegacyBucketBareIDOmitsEmptyTranscriptRef(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	current := transcripttest.NewBucketUnder(t, sh)
	legacy := filepath.Join(sh, "evener", "projects", "0123456789abcdef")
	transcripttest.SeedSessionSpec(t, legacy, transcripttest.SessionSpec{
		ID:        "02wMz5Txv5aIxgf9yVdd0N",
		Name:      "legacy read test",
		UpdatedAt: time.Now().UTC(),
	}, "legacy content")

	deps := &Sources{StateDir: current, SessionID: "02wMz5TxvEMoJEDTDGOTil"}
	result, err := execReadTranscript(context.Background(), deps, map[string]any{
		"transcript_ref": "02wMz5Txv5aIxgf9yVdd0N",
		"format":         "markdown",
	})
	if err != nil {
		t.Fatalf("read_transcript markdown: %v", err)
	}
	b, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	var env map[string]any
	if err := json.Unmarshal(b, &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	if ref, ok := env["transcript_ref"]; ok {
		t.Fatalf("transcript_ref = %q for a bucket no ref can name, want the field absent", ref)
	}
}

// TestReadOutlineTranscript_LegacyBucketBareIDOmitsEmptyTranscriptRef asserts
// the same omitempty invariant for the outline read format.
func TestReadOutlineTranscript_LegacyBucketBareIDOmitsEmptyTranscriptRef(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	current := transcripttest.NewBucketUnder(t, sh)
	legacy := filepath.Join(sh, "evener", "projects", "0123456789abcdef")
	transcripttest.SeedSessionSpec(t, legacy, transcripttest.SessionSpec{
		ID:        "02wMz5Txv5aIxgf9yVdd0N",
		Name:      "legacy read test",
		UpdatedAt: time.Now().UTC(),
	}, "legacy content")

	deps := &Sources{StateDir: current, SessionID: "02wMz5TxvEMoJEDTDGOTil"}
	result, err := execReadTranscript(context.Background(), deps, map[string]any{
		"transcript_ref": "02wMz5Txv5aIxgf9yVdd0N",
		"format":         "outline",
	})
	if err != nil {
		t.Fatalf("read_transcript outline: %v", err)
	}
	b, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	var env map[string]any
	if err := json.Unmarshal(b, &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	if ref, ok := env["transcript_ref"]; ok {
		t.Fatalf("transcript_ref = %q for a bucket no ref can name, want the field absent", ref)
	}
}

// TestReadRawTranscript_LegacyBucketBareIDOmitsEmptyTranscriptRef asserts the
// same omitempty invariant for the jsonl (raw) read format.
func TestReadRawTranscript_LegacyBucketBareIDOmitsEmptyTranscriptRef(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	current := transcripttest.NewBucketUnder(t, sh)
	legacy := filepath.Join(sh, "evener", "projects", "0123456789abcdef")
	transcripttest.SeedSessionSpec(t, legacy, transcripttest.SessionSpec{
		ID:        "02wMz5Txv5aIxgf9yVdd0N",
		Name:      "legacy read test",
		UpdatedAt: time.Now().UTC(),
	}, "legacy content")

	deps := &Sources{StateDir: current, SessionID: "02wMz5TxvEMoJEDTDGOTil"}
	result, err := execReadTranscript(context.Background(), deps, map[string]any{
		"transcript_ref": "02wMz5Txv5aIxgf9yVdd0N",
		"format":         "jsonl",
	})
	if err != nil {
		t.Fatalf("read_transcript jsonl: %v", err)
	}
	b, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	var env map[string]any
	if err := json.Unmarshal(b, &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	if ref, ok := env["transcript_ref"]; ok {
		t.Fatalf("transcript_ref = %q for a bucket no ref can name, want the field absent", ref)
	}
}

// TestOpenTranscriptFile_RefusesSymlinkedLeaf asserts that the default
// transcriptview.OpenTranscriptFile implementation (execenv.OpenRegularNoFollow) refuses a
// symlink at the leaf: the open uses O_NOFOLLOW and fstats the descriptor to
// confirm a regular file, so a symlink swapped in at the leaf between a
// filecheck.SymlinkErrorDeep check and the open is refused (ELOOP) rather than followed.
// This closes the leaf-level TOCTOU window that existed when transcriptview.OpenTranscriptFile
// was os.Open (which follows symlinks at the final component).
func TestOpenTranscriptFile_RefusesSymlinkedLeaf(t *testing.T) {
	t.Parallel()
	// OpenRegularNoFollow uses O_NOFOLLOW on unix; the !unix fallback
	// (open_regular_other.go) follows leaf symlinks, so this refusal
	// test is unix-only.
	if runtime.GOOS == "windows" || runtime.GOOS == "js" || runtime.GOOS == "wasip1" || runtime.GOOS == "plan9" {
		t.Skip("O_NOFOLLOW is unix-only; the portable fallback follows leaf symlinks")
	}
	// Create a real file and a symlink to it.
	realFile := filepath.Join(t.TempDir(), "real.transcript.jsonl")
	if err := os.WriteFile(realFile, []byte(`{"kind":"header"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link.transcript.jsonl")
	if err := os.Symlink(realFile, link); err != nil {
		t.Fatal(err)
	}

	// transcriptview.OpenTranscriptFile should refuse the symlink — O_NOFOLLOW at the leaf.
	rc, err := transcriptview.OpenTranscriptFile(link, "")
	if err == nil {
		_ = rc.Close()
		t.Fatal("transcriptview.OpenTranscriptFile opened a symlinked leaf; should refuse with O_NOFOLLOW")
	}
}

// TestListSessionMetas_SymlinkedMetaJSONRejected asserts that a symlinked
// .meta.json file pointing outside the state root does not surface in
// ListSessionMetas or find results. listSessionMetasFS uses afero.ReadDir
// which returns Lstat-based info on OsFs, so a symlinked .meta.json entry has
// ModeSymlink set and must be skipped by the IsRegular guard. Pre-fix: the
// entry passed the IsDir check and was loaded via afero.ReadFile which follows
// the symlink, surfacing metadata from outside the state root.
func TestListSessionMetas_SymlinkedMetaJSONRejected(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, sh)
	sid := "02wMz5TxvEMoJEDTDGOTil"

	// Write a real .meta.json outside the state root.
	outside := t.TempDir()
	realMeta := filepath.Join(outside, sid+".meta.json")
	if err := os.MkdirAll(filepath.Dir(realMeta), 0o755); err != nil {
		t.Fatal(err)
	}
	metaData := []byte(`{"id":"` + sid + `","name":"outside session","updated_at":"2026-01-01T00:00:00Z"}`)
	if err := os.WriteFile(realMeta, metaData, 0o644); err != nil {
		t.Fatal(err)
	}

	// Symlink the .meta.json into the bucket's sessions/ dir.
	sessDir := filepath.Join(bucket, "sessions")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(sessDir, sid+".meta.json")
	if err := os.Symlink(realMeta, linkPath); err != nil {
		t.Fatal(err)
	}

	// ListSessionMetas must not return the symlinked meta.
	metas, err := schema.ListSessionMetas(bucket)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range metas {
		if m.ID == sid {
			t.Fatalf("symlinked .meta.json for %q surfaced in ListSessionMetas; "+
				"symlinked metadata from outside the state root must be rejected", sid)
		}
	}

	// find must not return a record for the symlinked meta either.
	transcripttest.WriteTranscript(t, bucket, sid) // transcript must exist for find to consider it
	deps := &Sources{StateDir: bucket, SessionID: "02wMz5TxvAAAAAAAAAAAAAA"}
	env := decodeEnvelope(t, marshalFind(t, deps, map[string]any{}))
	// matches may be nil if the symlinked metadata was the only candidate
	// and was rejected — that is the expected outcome.
	if raw, ok := env["matches"]; ok && raw != nil {
		for _, m := range matchesFromEnvelope(t, env) {
			title, _ := m["title"].(string)
			if title == "outside session" {
				t.Fatalf("symlinked .meta.json surfaced in find results as " +
					"\"outside session\"; symlinked metadata must be rejected")
			}
		}
	}
}

func TestTranscriptToolsNilDeps(t *testing.T) {
	t.Parallel()
	tools := Tools(nil)
	if len(tools) != 1 {
		t.Fatalf("expected 1 tool (read_transcript only), got %d", len(tools))
	}
	if tools[0].Definition.Name != "read_transcript" {
		t.Fatalf("expected read_transcript, got %q", tools[0].Definition.Name)
	}
	for _, tl := range tools {
		if tl.Limit.MaxChars != MaxChars {
			t.Fatalf("expected MaxChars=%d, got %d", MaxChars, tl.Limit.MaxChars)
		}
	}
}

func TestTranscriptToolsWithStateDir(t *testing.T) {
	t.Parallel()
	deps := &Sources{StateDir: "/tmp/some-state"}
	tools := Tools(deps)
	if len(tools) != 2 {
		t.Fatalf("expected 2 tools, got %d", len(tools))
	}
}
func TestReadTranscriptToolRegistration(t *testing.T) {
	tl := readTranscriptTool(nil)
	if !tl.ReadOnly {
		t.Fatalf("expected read_transcript to be read-only")
	}
	if tl.Definition.Name != "read_transcript" {
		t.Fatalf("name = %q", tl.Definition.Name)
	}
}

func TestFindSessionTranscriptsTool(t *testing.T) {
	t.Parallel()
	tl := findSessionTranscriptsTool(&Sources{StateDir: "/tmp"})
	if tl.Definition.Name != "find_session_transcripts" {
		t.Fatalf("name = %q", tl.Definition.Name)
	}
}
func TestTranscriptToolMaxChars(t *testing.T) {
	t.Parallel()
	if MaxChars != 600_000 {
		t.Fatalf("MaxChars = %d, want 600000", MaxChars)
	}
}

func TestFindSessionTranscriptsToolRegistration(t *testing.T) {
	t.Parallel()
	tl := findSessionTranscriptsTool(&Sources{StateDir: "/tmp/some-state"})
	if !tl.ReadOnly {
		t.Fatalf("expected find_session_transcripts to be read-only")
	}
}

func TestReadTranscriptToolExec(t *testing.T) {
	t.Parallel()
	tl := readTranscriptTool(nil)
	// Call the Exec function with invalid args to verify it works
	_, err := tl.Exec(nil, nil, map[string]any{"source": "api_log"})
	if err == nil {
		t.Fatalf("expected source rejection, got %v", err)
	}
}

func TestFindSessionTranscriptsToolExec(t *testing.T) {
	t.Parallel()
	tl := findSessionTranscriptsTool(&Sources{StateDir: t.TempDir()})
	if tl.Exec == nil {
		t.Fatalf("expected Exec to be set")
	}
}

const rangeUserSessionID = "02wMz5Txv1C3Hut0M8GCeB"

func TestTranscriptRangeConfiguredLimitFailsCompletely(t *testing.T) {
	t.Parallel()
	root := transcripttest.NewBucket(t)
	transcripttest.SeedTranscript(t, root, schema.SessionMeta{ID: rangeUserSessionID},
		schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("a", 7000))),
		schema.NewTurn(schema.TurnUserInput, llm.User("u4362-registry-12ed")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("b", 7000))),
	)
	for _, limit := range []schema.ToolOutputLimit{{MaxChars: 2000}, {MaxChars: MaxChars, MaxLines: 5}} {
		t.Run(fmt.Sprintf("chars%d-lines%d", limit.MaxChars, limit.MaxLines), func(t *testing.T) {
			r := tool.NewRegistry()
			registered := readTranscriptTool(&Sources{StateDir: root, SessionID: rangeUserSessionID})
			registered.Limit = limit
			if err := r.Register(registered); err != nil {
				t.Fatal(err)
			}
			res := r.ExecuteCall(context.Background(), nil, llm.ToolCallData{ID: "range-read", Name: "read_transcript", Arguments: json.RawMessage(`{"range":"0-2"}`)})
			if !res.IsError || !errors.Is(res.Err, tool.ErrCompleteOutputExceedsLimit) || res.Truncated {
				t.Fatalf("limit %+v returned partial success: isError=%v err=%v truncated=%v", limit, res.IsError, res.Err, res.Truncated)
			}
		})
	}
}

func TestReadTranscriptPublicDefinitionContinuesSessionExpansion(t *testing.T) {
	dir := transcripttest.NewBucket(t)
	sessionID := identifier.MustNewSessionID()
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: sessionID, Model: "test-model"},
		schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("expanded", 4000))))
	transcripttest.SaveSessionSpec(t, dir, transcripttest.SessionSpec{ID: sessionID, UpdatedAt: time.Now().UTC()})

	deps := &Sources{StateDir: dir, SessionID: sessionID}
	registered := readTranscriptTool(deps)
	properties := registered.Definition.Parameters["properties"].(map[string]any)
	for _, name := range []string{"offset_bytes"} {
		if _, ok := properties[name]; !ok {
			t.Fatalf("read_transcript public definition is missing %q", name)
		}
	}

	first, err := registered.Exec(context.Background(), nil, map[string]any{
		"transcript_ref": sessionID,
		"expand_turn":    float64(0),
	})
	if err != nil {
		t.Fatalf("first read_transcript expansion: %v", err)
	}
	decode := func(value any) transcriptview.MarkdownEnvelope {
		t.Helper()
		complete := value.(tool.StateResult)
		if !complete.RequireCompleteOutput {
			t.Fatal("markdown handoff permits partial delivery")
		}
		var envelope transcriptview.MarkdownEnvelope
		if err := json.Unmarshal([]byte(complete.Output), &envelope); err != nil {
			t.Fatal(err)
		}
		return envelope
	}
	firstEnvelope := decode(first)
	if firstEnvelope.Continuation == nil || firstEnvelope.Continuation.OffsetBytes != 16<<10 {
		t.Fatalf("first continuation = %+v, want offset %d", firstEnvelope.Continuation, 16<<10)
	}

	second, err := registered.Exec(context.Background(), nil, map[string]any{
		"transcript_ref": sessionID,
		"expand_turn":    float64(0),
		"offset_bytes":   float64(firstEnvelope.Continuation.OffsetBytes),
	})
	if err != nil {
		t.Fatalf("continued read_transcript expansion: %v", err)
	}
	secondEnvelope := decode(second)
	if secondEnvelope.Expansion == nil || secondEnvelope.Expansion.OffsetBytes != 16<<10 {
		t.Fatalf("second expansion = %+v, want offset %d", secondEnvelope.Expansion, 16<<10)
	}
}

func TestReadTranscriptPublicSurfaceOmitsLegacyReaderAndPrivateOptions(t *testing.T) {
	t.Parallel()
	registered := readTranscriptTool(&Sources{StateDir: t.TempDir(), SessionID: "current"})
	properties := registered.Definition.Parameters["properties"].(map[string]any)
	for _, name := range []string{"source", "attempt_id", "body", "max_bytes"} {
		if _, ok := properties[name]; ok {
			t.Fatalf("read_transcript still exposes removed option %q", name)
		}
	}

	// The session is readable without the option, so each error below can only
	// come from refusing the option itself.
	dir := transcripttest.NewBucket(t)
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{ID: sessionID, UpdatedAt: time.Now().UTC()}, "semantic turn")
	readable := readTranscriptTool(&Sources{StateDir: dir, SessionID: sessionID})
	if _, err := readable.Exec(context.Background(), nil, map[string]any{"transcript_ref": "current", "expand_turn": float64(0)}); err != nil {
		t.Fatalf("read_transcript without removed options: %v", err)
	}
	for name, value := range map[string]any{
		"source":     "api_log",
		"attempt_id": "att_1",
		"body":       "request",
		"max_bytes":  float64(1024),
	} {
		args := map[string]any{"transcript_ref": "current", "expand_turn": float64(0), name: value}
		if _, err := readable.Exec(context.Background(), nil, args); err == nil {
			t.Errorf("read_transcript accepted removed option %q", name)
		}
	}

	names := map[string]bool{}
	for _, candidate := range Tools(&Sources{StateDir: t.TempDir(), SessionID: "current"}) {
		names[candidate.Definition.Name] = true
	}
	if names["read_session_transcript"] {
		t.Fatal("legacy read_session_transcript remains in the callable transcript tool surface")
	}
}
