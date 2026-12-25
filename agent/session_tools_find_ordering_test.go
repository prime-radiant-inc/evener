package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

func findRefs(t *testing.T, deps *toolDeps, args map[string]any) []string {
	t.Helper()
	var refs []string
	for _, m := range matchesFromEnvelope(t, decodeEnvelope(t, marshalFind(t, deps, args))) {
		ref, _ := m["transcript_ref"].(string)
		refs = append(refs, ref)
	}
	return refs
}

func TestFindOrdersNewestFirstWithIDTieBreakAndTheCurrentSessionLast(t *testing.T) {
	dir := newBucket(t)
	now := time.Now().UTC().Truncate(time.Second)
	const (
		oldest  = "02wMz5Txv1C3Hut0M8GCeB"
		current = "02wMz5TxvEMoJEDTDGOTil"
	)
	tied := []string{identifier.MustNewSessionID(), identifier.MustNewSessionID()}
	slices.Sort(tied)
	tieLow, tieHigh := tied[0], tied[1]
	for _, spec := range []findMetaSpec{
		{id: oldest, updated: now.Add(-2 * time.Hour)},
		{id: tieHigh, updated: now.Add(-time.Hour)},
		{id: tieLow, updated: now.Add(-time.Hour)},
		{id: current, updated: now},
	} {
		writeFindSession(t, dir, spec, "text")
	}
	deps := &toolDeps{stateDir: dir, sessionID: current}
	want := []string{"local:" + tieLow, "local:" + tieHigh, "local:" + oldest, "local:" + current}

	if got := findRefs(t, deps, map[string]any{}); !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
	// The limit keeps the first matches of that order, so the current session
	// is the first one cut.
	if got := findRefs(t, deps, map[string]any{"limit": 3.0}); !slices.Equal(got, want[:3]) {
		t.Fatalf("limited order = %v, want %v", got, want[:3])
	}
}

func TestFindFlagsAScanThatHitItsTranscriptBudget(t *testing.T) {
	dir := newBucket(t)
	spec := findMetaSpec{id: "02wMz5Txv1C3Hut0M8GCeB", updated: time.Now().UTC()}
	writeFindSession(t, dir, spec, "needle in the transcript")
	c := findCandidate{meta: schema.SessionMeta{ID: spec.id}, bucketDir: dir}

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
	writeFindSession(t, good, findMetaSpec{id: "02wMz5Txv1C3Hut0M8GCeB", updated: time.Now().UTC()}, "text")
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

func TestFormatFindSessionResultPassesThroughOtherValues(t *testing.T) {
	if got := formatFindSessionResult("raw"); got != "raw" {
		t.Fatalf("non-envelope result = %#v, want it unchanged", got)
	}
}

func TestFindSessionTranscriptsRejectsAMalformedChildrenRef(t *testing.T) {
	dir := newBucket(t)
	registered := findSessionTranscriptsTool(&toolDeps{stateDir: dir, sessionID: "02wMz5Txv1C3Hut0M8GCeB"})
	if _, err := registered.Exec(context.Background(), nil, map[string]any{"children_of": "local:bad/path"}); err == nil {
		t.Fatal("a malformed children_of ref was accepted")
	}
}
