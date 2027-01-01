package transcriptsearch

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
)

func TestStateHomeFor_ProjectBucket(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, sh)
	got := userdirs.StateHomeForBucketDir(bucket)
	if got != sh {
		t.Fatalf("expected %q, got %q", sh, got)
	}
}

func TestStateHomeFor_FlatDir(t *testing.T) {
	t.Parallel()
	flat := filepath.Join(t.TempDir(), "flat")
	if err := os.MkdirAll(flat, 0o755); err != nil {
		t.Fatal(err)
	}
	got := userdirs.StateHomeForBucketDir(flat)
	if got != "" {
		t.Fatalf("expected empty string for flat dir, got %q", got)
	}
}

// --- enumerateBuckets ---

func TestEnumerateBuckets_ReturnsBucketRoots(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	a := transcripttest.NewBucketUnder(t, sh)
	b := transcripttest.NewBucketUnder(t, sh)

	buckets, err := enumerateBuckets(sh)
	if err != nil {
		t.Fatalf("enumerateBuckets: %v", err)
	}
	if len(buckets) != 2 {
		t.Fatalf("expected 2 buckets, got %d: %v", len(buckets), buckets)
	}

	// Verify we get roots (not .../sessions)
	for _, b := range buckets {
		if strings.HasSuffix(b, "sessions") {
			t.Errorf("bucket %q ends with 'sessions'; should be the root", b)
		}
	}

	// Verify both known dirs are in the result
	found := map[string]bool{a: false, b: false}
	for _, bucket := range buckets {
		found[bucket] = true
	}
	for dir, ok := range found {
		if !ok {
			t.Errorf("bucket dir %q not in result", dir)
		}
	}
}

func TestEnumerateBuckets_EmptyStaleHome(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	buckets, err := enumerateBuckets(sh)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(buckets) != 0 {
		t.Fatalf("expected 0 buckets, got %d", len(buckets))
	}
}

// --- Resolve ---

func TestResolveTranscript_Current(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	transcripttest.WriteTranscript(t, dir, "02wMz5TxvEMoJEDTDGOTil")
	path, ref, err := Resolve("", dir, "02wMz5TxvEMoJEDTDGOTil")
	if err != nil || ref != "local:02wMz5TxvEMoJEDTDGOTil" || !strings.HasSuffix(path, "02wMz5TxvEMoJEDTDGOTil.transcript.jsonl") {
		t.Fatalf("path=%q ref=%q err=%v", path, ref, err)
	}
}

func TestResolveTranscript_CurrentKeyword(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	transcripttest.WriteTranscript(t, dir, "02wMz5TxvEMoJEDTDGOTil")
	path, ref, err := Resolve("current", dir, "02wMz5TxvEMoJEDTDGOTil")
	if err != nil || ref != "local:02wMz5TxvEMoJEDTDGOTil" || !strings.HasSuffix(path, "02wMz5TxvEMoJEDTDGOTil.transcript.jsonl") {
		t.Fatalf("path=%q ref=%q err=%v", path, ref, err)
	}
}

func TestResolveTranscript_LocalRefVariants(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		sessionID string
		selector  string
		wantRef   string
	}{
		{
			name:      "ExplicitLocalRef",
			sessionID: "02wMz5Txv2enqVTitaig6F",
			selector:  "local:02wMz5Txv2enqVTitaig6F",
			wantRef:   "local:02wMz5Txv2enqVTitaig6F",
		},
		{
			name:      "BareIDInCurrentBucket",
			sessionID: "02wMz5Txv47YP64RR3B9YJ",
			selector:  "02wMz5Txv47YP64RR3B9YJ",
			wantRef:   "local:02wMz5Txv47YP64RR3B9YJ",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir := transcripttest.NewBucket(t)
			transcripttest.WriteTranscript(t, dir, c.sessionID)
			path, ref, err := Resolve(c.selector, dir, "02wMz5TxvEMoJEDTDGOTil")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if ref != c.wantRef {
				t.Fatalf("expected ref %q, got %q", c.wantRef, ref)
			}
			if !strings.HasSuffix(path, c.sessionID+".transcript.jsonl") {
				t.Fatalf("unexpected path %q", path)
			}
		})
	}
}

func TestResolveTranscript_BareIDInOtherBucket(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	a := transcripttest.NewBucketUnder(t, sh)
	b := transcripttest.NewBucketUnder(t, sh)
	// Only write the transcript in b, not in a.
	transcripttest.WriteTranscript(t, b, "02wMz5Txv5aIxgf9yVdd0N")

	path, ref, err := Resolve("02wMz5Txv5aIxgf9yVdd0N", a, "02wMz5TxvEMoJEDTDGOTil")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	bHash := filepath.Base(b)
	expectedRef := "proj:" + bHash + ":02wMz5Txv5aIxgf9yVdd0N"
	if ref != expectedRef {
		t.Fatalf("expected ref %q, got %q", expectedRef, ref)
	}
	if !strings.HasSuffix(path, "02wMz5Txv5aIxgf9yVdd0N.transcript.jsonl") {
		t.Fatalf("unexpected path %q", path)
	}
}

func TestResolveTranscript_AmbiguousBareID(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	a := transcripttest.NewBucketUnder(t, sh)
	b := transcripttest.NewBucketUnder(t, sh)
	transcripttest.WriteTranscript(t, a, "02wMz5Txv733WHFsVy66SR")
	transcripttest.WriteTranscript(t, b, "02wMz5Txv733WHFsVy66SR")
	_, _, err := Resolve("02wMz5Txv733WHFsVy66SR", a, "02wMz5TxvEMoJEDTDGOTil")
	bHash := filepath.Base(b)
	expectedBRef := "proj:" + bHash + ":02wMz5Txv733WHFsVy66SR"
	if err == nil || !strings.Contains(err.Error(), "local:02wMz5Txv733WHFsVy66SR") || !strings.Contains(err.Error(), expectedBRef) {
		t.Fatalf("expected ambiguity error with candidates local:02wMz5Txv733WHFsVy66SR and %s, got %v", expectedBRef, err)
	}
}

func TestResolveTranscript_UnknownBareID(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	_, _, err := Resolve("02wMz5TxvEMoJEDTDGOTil", dir, "02wMz5TxvEMoJEDTDGOTil")
	if err == nil {
		t.Fatal("expected error for unknown session id")
	}
	if !strings.Contains(err.Error(), "unknown session") {
		t.Fatalf("expected 'unknown session' in error, got %v", err)
	}
}

func TestResolveTranscript_TraversalSelector(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	_, _, err := Resolve("../etc/passwd", dir, "02wMz5TxvEMoJEDTDGOTil")
	if err == nil {
		t.Fatal("expected error for traversal-like selector")
	}
}

func TestResolveTranscript_ExplicitLocalRefMissing(t *testing.T) {
	t.Parallel()
	dir := transcripttest.NewBucket(t)
	// local: ref for a session that doesn't exist
	_, _, err := Resolve("local:02wMz5Txv8Vo4rqb3QYZuV", dir, "02wMz5TxvEMoJEDTDGOTil")
	if err == nil {
		t.Fatal("expected error for missing local ref")
	}
}

func TestResolveTranscript_ExplicitProjRef(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	a := transcripttest.NewBucketUnder(t, sh)
	b := transcripttest.NewBucketUnder(t, sh)
	transcripttest.WriteTranscript(t, b, "02wMz5Txv9yYdSRJat13MZ")
	bHash := filepath.Base(b)
	ref := "proj:" + bHash + ":02wMz5Txv9yYdSRJat13MZ"
	path, gotRef, err := Resolve(ref, a, "02wMz5TxvEMoJEDTDGOTil")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gotRef != ref {
		t.Fatalf("expected ref %q, got %q", ref, gotRef)
	}
	if !strings.HasSuffix(path, "02wMz5Txv9yYdSRJat13MZ.transcript.jsonl") {
		t.Fatalf("unexpected path %q", path)
	}
}

func TestResolveTranscript_ProjRefFlatStateDir(t *testing.T) {
	t.Parallel()
	// A flat state dir (not under evener/projects/<hash>) has no project root,
	// so a proj:<hash>:<id> ref must return the "no project root" error.
	flat := filepath.Join(t.TempDir(), "flatstate")
	if err := os.MkdirAll(filepath.Join(flat, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, err := Resolve("proj:project-a-0123456789:02wMz5TxvBRJC3228LTWod", flat, "02wMz5TxvEMoJEDTDGOTil")
	if err == nil || !strings.Contains(err.Error(), "no project root") {
		t.Fatalf("expected 'no project root' error for proj ref in flat dir, got %v", err)
	}
}

func TestResolveTranscript_FlatStateDirBareIDOnly(t *testing.T) {
	t.Parallel()
	// A flat dir (not under evener/projects/<hash>) means stateHomeFor returns "".
	// Bare ID search should only look in the current bucket.
	flat := filepath.Join(t.TempDir(), "flatstate")
	if err := os.MkdirAll(filepath.Join(flat, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	transcripttest.WriteTranscript(t, flat, "02wMz5TxvCu3kdckfnw0Gh")
	path, ref, err := Resolve("02wMz5TxvCu3kdckfnw0Gh", flat, "02wMz5TxvEMoJEDTDGOTil")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ref != "local:02wMz5TxvCu3kdckfnw0Gh" {
		t.Fatalf("expected local ref, got %q", ref)
	}
	if !strings.HasSuffix(path, "02wMz5TxvCu3kdckfnw0Gh.transcript.jsonl") {
		t.Fatalf("unexpected path %q", path)
	}
}

// TestResolveTranscript_CleanBreakLegacyLocalStateUnchanged verifies that a
// local: ref into a legacy-named bucket resolves to the transcript in that
// bucket (the local: path is bucket-relative and does not depend on the
// bucket name passing ValidateProjectID), and that a proj: ref to the
// clean-break bucket still works. It also asserts the legacy transcript file
// is not modified by the lookup. The earlier "local:01ARZ..." sid used here
// is a ULID-style id (26 chars) that fails ValidateSessionID (which requires
// exactly 22 base62 chars), so the local: ref for it returns an error — that
// error is from the session-id validation, not from bucket-name rejection.
func TestResolveTranscript_CleanBreakLegacyLocalStateUnchanged(t *testing.T) {
	t.Parallel()
	stateHome := t.TempDir()
	legacyBucket := filepath.Join(stateHome, "evener", "projects", "0123456789abcdef")
	newBucket := filepath.Join(stateHome, "evener", "projects", cleanBreakProjectID)
	if err := os.MkdirAll(filepath.Join(legacyBucket, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(newBucket, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	legacyPath := filepath.Join(legacyBucket, "sessions", "01ARZ3NDEKTSV4RRFFQ69G5FAV.transcript.jsonl")
	legacyBytes := []byte("legacy transcript\n")
	if err := os.WriteFile(legacyPath, legacyBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	legacyInfo, err := os.Stat(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	transcripttest.WriteTranscript(t, legacyBucket, cleanBreakSessionID)
	transcripttest.WriteTranscript(t, newBucket, cleanBreakSessionID)

	if _, _, err := Resolve("local:01ARZ3NDEKTSV4RRFFQ69G5FAV", legacyBucket, cleanBreakSessionID); err == nil {
		t.Fatal("local ref with invalid (ULID-length) session id unexpectedly resolved")
	}
	path, ref, err := Resolve("proj:"+cleanBreakProjectID+":"+cleanBreakSessionID, newBucket, "")
	if err != nil {
		t.Fatalf("new local session did not resolve: %v", err)
	} else if path == "" || ref != "proj:"+cleanBreakProjectID+":"+cleanBreakSessionID {
		t.Fatalf("resolved path/ref = %q/%q", path, ref)
	}

	gotBytes, err := os.ReadFile(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	gotInfo, err := os.Stat(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBytes, legacyBytes) || !gotInfo.ModTime().Equal(legacyInfo.ModTime()) {
		t.Fatalf("legacy fixture changed: bytes=%q mtime=%v want bytes=%q mtime=%v", gotBytes, gotInfo.ModTime(), legacyBytes, legacyInfo.ModTime())
	}
}

// TestEnumerateBuckets_CleanBreakIncludesLegacyProjectBucket verifies that
// enumerateBuckets returns both the clean-break (valid-named) bucket and the
// legacy pure-hash bucket — the agent-side counterpart to PR #2163's doctor
// sweep, which stopped filtering by ValidateProjectID. Sessions in
// legacy-named buckets must be findable by bare session id.
func TestEnumerateBuckets_CleanBreakIncludesLegacyProjectBucket(t *testing.T) {
	t.Parallel()
	stateHome := t.TempDir()
	for _, projectID := range []string{"0123456789abcdef", cleanBreakProjectID} {
		if err := os.MkdirAll(filepath.Join(stateHome, "evener", "projects", projectID, "sessions"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	buckets, err := enumerateBuckets(stateHome)
	if err != nil {
		t.Fatal(err)
	}
	if len(buckets) != 2 {
		t.Fatalf("buckets = %v, want 2 (legacy + clean-break)", buckets)
	}
	names := map[string]bool{}
	for _, b := range buckets {
		names[filepath.Base(b)] = true
	}
	if !names["0123456789abcdef"] {
		t.Errorf("legacy bucket 0123456789abcdef missing from enumeration")
	}
	if !names[cleanBreakProjectID] {
		t.Errorf("clean-break bucket %q missing from enumeration", cleanBreakProjectID)
	}
}

// --- FU3: legacy-named bucket enumeration ---

// TestEnumerateBuckets_IncludesLegacyNamedBucket verifies that enumerateBuckets
// returns legacy-named bucket dirs (names identifier.ValidateProjectID rejects)
// alongside normal ones. PR #2163 made the doctor's globBuckets stop filtering
// by name; this is the agent-side counterpart.
func TestEnumerateBuckets_IncludesLegacyNamedBucket(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	normal := transcripttest.NewBucketUnder(t, sh)
	// "0123456789abcdef": pure hex, no readable-portion/suffix split, so
	// identifier.ValidateProjectID rejects it.
	legacy := filepath.Join(sh, "evener", "projects", "0123456789abcdef")
	if err := os.MkdirAll(filepath.Join(legacy, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}

	buckets, err := enumerateBuckets(sh)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, b := range buckets {
		found[filepath.Base(b)] = true
	}
	if !found[filepath.Base(normal)] {
		t.Errorf("normal bucket %q missing from enumeration", filepath.Base(normal))
	}
	if !found["0123456789abcdef"] {
		t.Errorf("legacy bucket 0123456789abcdef missing from enumeration")
	}
}

// TestResolveTranscript_BareIDInLegacyBucket verifies that Resolve
// finds a session in a legacy-named sibling bucket by bare session id. The
// bucket name fails ValidateProjectID, so the returned ref must be absent or
// grammar-consumable (round-trip through DecodeRef).
func TestResolveTranscript_BareIDInLegacyBucket(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	current := transcripttest.NewBucketUnder(t, sh)
	// "0123456789abcdef": no readable-portion/suffix split, so
	// identifier.ValidateProjectID rejects it.
	legacy := filepath.Join(sh, "evener", "projects", "0123456789abcdef")
	transcripttest.WriteTranscript(t, legacy, "02wMz5Txv5aIxgf9yVdd0N")

	path, ref, err := Resolve("02wMz5Txv5aIxgf9yVdd0N", current, "02wMz5TxvEMoJEDTDGOTil")
	if err != nil {
		t.Fatalf("bare id in legacy bucket not found: %v", err)
	}
	if !strings.HasSuffix(path, "02wMz5Txv5aIxgf9yVdd0N.transcript.jsonl") {
		t.Fatalf("path = %q, want suffix %q", path, "02wMz5Txv5aIxgf9yVdd0N.transcript.jsonl")
	}
	// The bucket name fails ValidateProjectID, so no ref can name it.
	if ref != "" {
		t.Fatalf("ref = %q for a bucket no ref can name, want none", ref)
	}
}

// TestFind_LegacyBucketOmitsEmptyTranscriptRef asserts that a find result for
// a session in a legacy-named bucket (whose name fails ValidateProjectID, so
// bucketref.RefFor returns "") never surfaces an empty transcript_ref. The JSON wire
// format must omit the field entirely (omitempty) — a model copying an empty
// transcript_ref would silently read the current session via Resolve.
func TestFind_LegacyBucketOmitsEmptyTranscriptRef(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	current := transcripttest.NewBucketUnder(t, sh)
	// "0123456789abcdef": no readable-portion/suffix split, so
	// identifier.ValidateProjectID rejects it.
	legacy := filepath.Join(sh, "evener", "projects", "0123456789abcdef")

	now := time.Now().UTC().Truncate(time.Second)
	transcripttest.SeedSessionSpec(t, legacy, transcripttest.SessionSpec{
		ID:        "02wMz5Txv5aIxgf9yVdd0N",
		Name:      "legacy bucket session",
		UpdatedAt: now,
	}, "legacy content")

	deps := findHost{stateDir: current, sessionID: "02wMz5TxvEMoJEDTDGOTil"}
	matches := matchesFromEnvelope(t, decodeEnvelope(t, marshalFind(t, deps,
		Request{Scope: scopeAllProjects})))

	var legacyMatch map[string]any
	for _, m := range matches {
		if title, _ := m["title"].(string); title == "legacy bucket session" {
			legacyMatch = m
		}
	}
	if legacyMatch == nil {
		t.Fatalf("legacy bucket session not found in all_projects results; got %d matches", len(matches))
	}

	// transcript_ref must be absent (not "") when bucketref.RefFor returns empty.
	if ref, ok := legacyMatch["transcript_ref"]; ok {
		t.Fatalf("transcript_ref = %q for a bucket no ref can name, want the field absent", ref)
	}
}

// TestResolveTranscript_AmbiguousBareIDTwoLegacyBuckets asserts that when a
// bare session id is found in two legacy-named sibling buckets (both fail
// ValidateProjectID, so bucketref.RefFor returns "" for both), the ambiguity error
// message names both bucket directories — mirroring the doctor's
// locateAcrossBuckets which prints bucket names. Currently the candidate list
// is empty because bucketref.RefFor returns "" for grammar-incompatible names.
func TestResolveTranscript_AmbiguousBareIDTwoLegacyBuckets(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	current := transcripttest.NewBucketUnder(t, sh)
	// Both names are pure hex with no '-' separator, so ValidateProjectID
	// rejects them.
	legacy1 := filepath.Join(sh, "evener", "projects", "0123456789abcdef")
	legacy2 := filepath.Join(sh, "evener", "projects", "fedcba9876543210")
	transcripttest.WriteTranscript(t, legacy1, "02wMz5Txv5aIxgf9yVdd0N")
	transcripttest.WriteTranscript(t, legacy2, "02wMz5Txv5aIxgf9yVdd0N")

	_, _, err := Resolve("02wMz5Txv5aIxgf9yVdd0N", current, "02wMz5TxvEMoJEDTDGOTil")
	if err == nil {
		t.Fatal("expected ambiguity error for session in two legacy buckets")
	}
	msg := err.Error()
	if !strings.Contains(msg, "0123456789abcdef") {
		t.Errorf("ambiguity error does not name legacy bucket 0123456789abcdef: %q", msg)
	}
	if !strings.Contains(msg, "fedcba9876543210") {
		t.Errorf("ambiguity error does not name legacy bucket fedcba9876543210: %q", msg)
	}
}

// TestResolveTranscript_AmbiguityMessageDoesNotPresentBucketNamesAsRefs
// asserts that the ambiguity error does NOT present raw bucket dirnames as
// "candidate refs" — a proj:<name>:<id> ref is rejected by the explicit-ref
// branch for legacy names, so they are not usable selectors. The message
// must present bucket names as context (where the session was found), not
// as refs the model can pass back.
func TestResolveTranscript_AmbiguityMessageDoesNotPresentBucketNamesAsRefs(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	current := transcripttest.NewBucketUnder(t, sh)
	legacy1 := filepath.Join(sh, "evener", "projects", "0123456789abcdef")
	legacy2 := filepath.Join(sh, "evener", "projects", "fedcba9876543210")
	transcripttest.WriteTranscript(t, legacy1, "02wMz5Txv5aIxgf9yVdd0N")
	transcripttest.WriteTranscript(t, legacy2, "02wMz5Txv5aIxgf9yVdd0N")

	_, _, err := Resolve("02wMz5Txv5aIxgf9yVdd0N", current, "02wMz5TxvEMoJEDTDGOTil")
	if err == nil {
		t.Fatal("expected ambiguity error for session in two legacy buckets")
	}
	msg := err.Error()
	// Bucket names must be present as context.
	if !strings.Contains(msg, "0123456789abcdef") {
		t.Errorf("ambiguity error does not name legacy bucket 0123456789abcdef: %q", msg)
	}
	if !strings.Contains(msg, "fedcba9876543210") {
		t.Errorf("ambiguity error does not name legacy bucket fedcba9876543210: %q", msg)
	}
	// Must NOT present them as "candidate refs" — they are not usable selectors.
	if strings.Contains(msg, "candidate refs") {
		t.Errorf("ambiguity error presents bucket names as candidate refs: %q", msg)
	}
}

// TestFind_LegacyBucketTextFormatShowsBareIDAddressing asserts that the find
// text-format output for a legacy-bucket session (no transcript_ref) tells
// the model the session is addressable by its bare session ID. The record
// already carries the session id; the text format must make the addressing
// explicit so a model knows how to read the session without a proj: ref.
func TestFind_LegacyBucketTextFormatShowsBareIDAddressing(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	current := transcripttest.NewBucketUnder(t, sh)
	legacy := filepath.Join(sh, "evener", "projects", "0123456789abcdef")

	now := time.Now().UTC().Truncate(time.Second)
	legacyID := "02wMz5Txv5aIxgf9yVdd0N"
	transcripttest.SeedSessionSpec(t, legacy, transcripttest.SessionSpec{
		ID:        legacyID,
		Name:      "legacy bucket session",
		UpdatedAt: now,
	}, "legacy content")

	deps := findHost{stateDir: current, sessionID: "02wMz5TxvEMoJEDTDGOTil"}
	env, err := deps.find(context.Background(), Request{Scope: scopeAllProjects})
	if err != nil {
		t.Fatalf("execFindSessionTranscripts: %v", err)
	}
	text := FormatFindings(env)
	if !strings.Contains(text, legacyID) {
		t.Fatalf("find text format does not mention the bare session ID %q; model cannot address the session:\n%s", legacyID, text)
	}
}

// TestEnumerateBuckets_SkipsSymlinkedBucket asserts that a symlink under
// evener/projects/ pointing outside the state root is NOT enumerated as a
// bucket. enumerateBuckets uses os.Stat (follows symlinks), so a symlinked
// entry is indistinguishable from a real directory and can expose transcripts
// outside the state root. The sibling-job path (locateLocalJob) already skips
// symlinks via entry.Type()&os.ModeSymlink; enumerateBuckets must do the same.
func TestEnumerateBuckets_SkipsSymlinkedBucket(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	normal := transcripttest.NewBucketUnder(t, sh)
	// A directory outside the state root that the symlink will point to.
	outside := t.TempDir()
	sessDir := filepath.Join(outside, "sessions")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Symlink under projects/ pointing to the outside dir.
	linkPath := filepath.Join(sh, "evener", "projects", "symlink-bucket")
	if err := os.Symlink(outside, linkPath); err != nil {
		t.Fatal(err)
	}

	buckets, err := enumerateBuckets(sh)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range buckets {
		if filepath.Base(b) == "symlink-bucket" {
			t.Fatalf("symlinked bucket was enumerated; symlinks must be skipped to prevent exposure outside the state root")
		}
	}
	// Normal bucket must still be present.
	found := false
	for _, b := range buckets {
		if filepath.Base(b) == filepath.Base(normal) {
			found = true
		}
	}
	if !found {
		t.Errorf("normal bucket %q missing from enumeration", filepath.Base(normal))
	}
}

// TestResolveTranscript_ExplicitProjRefRejectsSymlinkedBucket asserts that an
// explicit proj:<bucket>:<sid> ref pointing at a symlinked bucket is REJECTED.
// enumerateBuckets skips symlinks (os.Lstat), but the explicit
// proj: branch resolves the bucket by filepath.Join(stateHome, "evener",
// "projects", projectID) followed by os.Stat — which FOLLOWS symlinks. A
// symlink with a grammar-valid name (e.g. link-0123456789, which passes
// ValidateProjectID) bypasses the enumeration protection and exposes
// transcripts outside the state root. The explicit-ref branch must Lstat the
// joined bucket path and reject symlinks before any content access, and the
// read path must reject symlinked transcript files too.
func TestResolveTranscript_ExplicitProjRefRejectsSymlinkedBucket(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	current := transcripttest.NewBucketUnder(t, sh)
	// A directory outside the state root that the symlink will point to.
	outside := t.TempDir()
	outsideSess := filepath.Join(outside, "sessions")
	if err := os.MkdirAll(outsideSess, 0o755); err != nil {
		t.Fatal(err)
	}
	const sid = "02wMz5Txv9yYdSRJat13MZ"
	transcripttest.WriteTranscript(t, outside, sid)
	// Symlink under projects/ with a grammar-valid name pointing outside.
	const linkName = "link-0123456789" // passes ValidateProjectID
	linkPath := filepath.Join(sh, "evener", "projects", linkName)
	if err := os.Symlink(outside, linkPath); err != nil {
		t.Fatal(err)
	}
	// Explicit proj: ref currently reads THROUGH the symlink — must be rejected.
	ref := "proj:" + linkName + ":" + sid
	_, _, err := Resolve(ref, current, "02wMz5TxvEMoJEDTDGOTil")
	if err == nil {
		t.Fatalf("explicit proj: ref to symlinked bucket resolved through the symlink; symlinks must be rejected to prevent exposure outside the state root")
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected error mentioning symlink for symlinked bucket ref, got: %v", err)
	}
}

// TestResolveTranscript_CurrentSessionRejectsSymlinkedTranscript asserts that
// the ""/"current" fast-path rejects a symlinked current-session transcript.
// The fast-path returns transcriptPath with no symlinkError, while bare-ID,
// local:, and proj: paths all reject symlinks. A symlinked current transcript
// could point outside the state root.
func TestResolveTranscript_CurrentSessionRejectsSymlinkedTranscript(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	current := transcripttest.NewBucketUnder(t, sh)
	const sid = "02wMz5TxvEMoJEDTDGOTil"
	// Write a real transcript outside the state root and symlink it in.
	outside := t.TempDir()
	realPath := filepath.Join(outside, "02wMz5TxvEMoJEDTDGOTil.transcript.jsonl")
	if err := os.WriteFile(realPath, []byte(`{"kind":"header"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkPath := schema.SessionTranscriptPath(current, sid)
	if err := os.Symlink(realPath, linkPath); err != nil {
		t.Fatal(err)
	}
	// "" fast-path currently reads THROUGH the symlink — must be rejected.
	_, _, err := Resolve("", current, sid)
	if err == nil {
		t.Fatal("current-session fast-path resolved through symlinked transcript; must be rejected")
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected error mentioning symlink, got: %v", err)
	}
	// "current" keyword must also reject.
	_, _, err = Resolve("current", current, sid)
	if err == nil {
		t.Fatal("current keyword resolved through symlinked transcript; must be rejected")
	}
}

// TestResolveTranscript_SymlinkedSessionsDirRejected asserts that a
// symlinked sessions/ directory between the bucket dir and the transcript
// file is rejected. symlinkError Lstats only the final path; os.Lstat follows
// every path element except the last, so sessions/ being a symlink is not
// detected by symlinkError on the transcript file. A component-walk that
// Lstats each path element under the bucket dir must catch this.
func TestResolveTranscript_SymlinkedSessionsDirRejected(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	current := transcripttest.NewBucketUnder(t, sh)
	// Remove the real sessions dir and symlink sessions/ to an outside dir.
	os.RemoveAll(filepath.Join(current, "sessions"))
	outsideSess := filepath.Join(t.TempDir(), "sessions")
	if err := os.MkdirAll(outsideSess, 0o755); err != nil {
		t.Fatal(err)
	}
	const sid = "02wMz5Txv9yYdSRJat13MZ"
	if err := os.WriteFile(filepath.Join(outsideSess, sid+".transcript.jsonl"),
		[]byte(`{"kind":"header"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSess, filepath.Join(current, "sessions")); err != nil {
		t.Fatal(err)
	}
	// proj: ref currently reads THROUGH the symlinked sessions/ — must reject.
	_, _, err := Resolve("local:"+sid, current, "02wMz5TxvEMoJEDTDGOTil")
	if err == nil {
		t.Fatal("symlinked sessions/ dir escaped protection; must be rejected")
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected error mentioning symlink, got: %v", err)
	}
}

// TestResolveTranscript_BareIDIgnoresSymlinkedFile asserts
// that a symlinked transcript file in one bucket does NOT count as a match
// in findBareIDBuckets. findBareIDBuckets checks existence via
// existsNonSymlink, which uses filecheck.SymlinkErrorDeep (component walk with Lstat)
// plus a final Lstat — a symlinked file is rejected and never enters the
// match set. With a real file in another bucket, the symlinked file is
// skipped and the bare ID resolves to the one real bucket without a
// spurious "ambiguous" error.
func TestResolveTranscript_BareIDIgnoresSymlinkedFile(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	current := transcripttest.NewBucketUnder(t, sh)
	other := transcripttest.NewBucketUnder(t, sh)
	const sid = "02wMz5Txv9yYdSRJat13MZ"
	// Real transcript in the other bucket.
	transcripttest.WriteTranscript(t, other, sid)
	// Symlinked transcript in the current bucket pointing outside.
	outside := t.TempDir()
	realPath := filepath.Join(outside, sid+".transcript.jsonl")
	if err := os.WriteFile(realPath, []byte(`{"kind":"header"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkPath := schema.SessionTranscriptPath(current, sid)
	if err := os.Symlink(realPath, linkPath); err != nil {
		t.Fatal(err)
	}
	// Bare ID must resolve to the one real bucket, not spuriously ambiguous.
	path, _, err := Resolve(sid, current, "02wMz5TxvEMoJEDTDGOTil")
	if err != nil {
		t.Fatalf("expected successful resolution to the real bucket, got: %v", err)
	}
	if !strings.Contains(path, filepath.Base(other)) {
		t.Fatalf("expected path in bucket %q, got %q", filepath.Base(other), path)
	}
}

// TestSymlinkErrorDeep_SymlinkedAncestorAboveStateRootDoesNotBreakReads
// asserts that a symlinked ancestor ABOVE the state root (e.g. a symlinked
// $HOME or /tmp on macOS: /var -> /private/var) does not cause reads to fail.
// filecheck.SymlinkErrorDeep walks every ancestor up to /, Lstat-ing each
// one. When the state root is under a symlinked path, every read fails with
// "traverses a symlink" even though nothing under the state root is a
// symlink. The walk must be bounded to the state root (or bucket dir).
//
// The unbounded walk is a functional regression — the threat model does not
// cover ancestors of a runtime-configured path.
func TestSymlinkErrorDeep_SymlinkedAncestorAboveStateRootDoesNotBreakReads(t *testing.T) {
	t.Parallel()
	// Real state home with a bucket and transcript.
	realHome := t.TempDir()
	bucket := filepath.Join(realHome, "evener", "projects", "test-0123456789")
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	sid := "02wMz5TxvEMoJEDTDGOTil"
	transcripttest.WriteTranscript(t, bucket, sid)

	// Symlink the home, simulating a symlinked $HOME or /tmp.
	linkedHome := filepath.Join(t.TempDir(), "linked-home")
	if err := os.Symlink(realHome, linkedHome); err != nil {
		t.Fatal(err)
	}
	linkedBucket := filepath.Join(linkedHome, "evener", "projects", "test-0123456789")

	// A bare-ID read through the symlinked ancestor should succeed — the
	// symlink is above the state root, not within it. filecheck.SymlinkErrorDeep is
	// bounded by the state home root, so it does not walk above it.
	_, _, err := Resolve(sid, linkedBucket, sid)
	if err != nil {
		t.Fatalf("read through symlinked ancestor above state root failed: %v", err)
	}
}

// TestCollectCandidates_SkipsSymlinkedSessionsDir asserts that
// collectCandidates does not return metas from a bucket whose sessions/
// directory is a symlink pointing outside the state root. ListSessionMetas
// uses afero.ReadDir which follows symlinked directories, so metas from
// outside the state root surface in find + children_of results while
// read_transcript rejects them (find returns refs read_transcript rejects).
func TestCollectCandidates_SkipsSymlinkedSessionsDir(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, sh)

	// Write a real meta to an outside dir, then symlink sessions/ to it.
	outside := t.TempDir()
	sid := "02wMz5TxvEMoJEDTDGOTil"
	transcripttest.SaveSessionSpec(t, outside, transcripttest.SessionSpec{ID: sid})

	// Replace the bucket's sessions/ with a symlink to the outside dir.
	if err := os.RemoveAll(filepath.Join(bucket, "sessions")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "sessions"), filepath.Join(bucket, "sessions")); err != nil {
		t.Fatal(err)
	}

	// collectCandidates should return 0 candidates — the symlinked sessions/
	// points outside the state root.
	candidates, _ := collectCandidates([]string{bucket}, bucket)
	if len(candidates) != 0 {
		t.Fatalf("collectCandidates returned %d candidates from symlinked sessions/; should skip", len(candidates))
	}
}

// TestTranscriptExists_RejectsSymlinkedFile asserts that transcriptExists
// returns false for a symlinked transcript file. transcriptExists uses
// filecheck.SymlinkErrorDeep + os.Lstat, so a symlinked file is rejected and never
// surfaces in find results — read_transcript rejects it too.
func TestTranscriptExists_RejectsSymlinkedFile(t *testing.T) {
	t.Parallel()
	bucket := transcripttest.NewBucket(t)
	sid := "02wMz5TxvEMoJEDTDGOTil"

	// Write a real transcript outside the bucket and symlink it in.
	outside := t.TempDir()
	realPath := filepath.Join(outside, sid+".transcript.jsonl")
	if err := os.WriteFile(realPath, []byte(`{"kind":"header"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkPath := schema.SessionTranscriptPath(bucket, sid)
	if err := os.Symlink(realPath, linkPath); err != nil {
		t.Fatal(err)
	}

	// transcriptExists should return false — the file is a symlink.
	if transcriptExists(bucket, sid) {
		t.Fatal("transcriptExists returned true for a symlinked file; should reject symlinks")
	}
}

// TestTranscriptExists_RejectsDirectoryAtTranscriptPath asserts that a
// directory placed at the transcript path (where <id>.transcript.jsonl should
// be a regular file) does not count as a match. Pre-fix: existsNonSymlink only
// checked ModeSymlink — a directory has no ModeSymlink bit, so it passed and
// transcriptExists returned true, surfacing a non-file as a readable transcript.
// Post-fix: existsNonSymlink requires Mode().IsRegular() so a directory is
// rejected. The session must also not surface in find results, since
// recordsUpTo calls transcriptExists before building a record.
func TestTranscriptExists_RejectsDirectoryAtTranscriptPath(t *testing.T) {
	t.Parallel()
	bucket := transcripttest.NewBucket(t)
	sid := "02wMz5TxvEMoJEDTDGOTil"

	// Write a meta so find would consider this session a candidate.
	transcripttest.SaveSessionSpec(t, bucket, transcripttest.SessionSpec{
		ID:   sid,
		Name: "directory session",
	})

	// Create a directory at the transcript path instead of a regular file.
	dirPath := schema.SessionTranscriptPath(bucket, sid)
	if err := os.MkdirAll(dirPath, 0o755); err != nil {
		t.Fatalf("mkdir at transcript path: %v", err)
	}

	// transcriptExists must return false — a directory is not a regular file.
	if transcriptExists(bucket, sid) {
		t.Fatal("transcriptExists returned true for a directory at the transcript path; " +
			"existsNonSymlink must require IsRegular so non-regular entries are rejected")
	}

	// find must not return a record for this session — recordsUpTo gates on
	// transcriptExists, so a directory-as-transcript must not surface.
	deps := findHost{stateDir: bucket, sessionID: "02wMz5TxvAAAAAAAAAAAAAA"}
	env := decodeEnvelope(t, marshalFind(t, deps, Request{}))
	// matches may be nil if the directory-as-transcript was the only candidate
	// and was rejected — that is the expected outcome.
	if raw, ok := env["matches"]; ok && raw != nil {
		for _, m := range matchesFromEnvelope(t, env) {
			title, _ := m["title"].(string)
			if title == "directory session" {
				t.Fatalf("session with a directory at the transcript path surfaced in " +
					"find results; transcriptExists must reject non-regular entries")
			}
		}
	}
}

// TestFindBareIDBuckets_SymlinkedSessionsDirDoesNotMatch asserts that
// findBareIDBuckets does not count a bucket whose sessions/ is a symlink as
// a match. existsNonSymlink uses filecheck.SymlinkErrorDeep with the bucket dir as
// root, which walks every component (including sessions/) with Lstat, so a
// symlinked sessions/ dir is detected and the file behind it never enters
// the match set — upholding the helper's "never enter the match set" claim.
func TestFindBareIDBuckets_SymlinkedSessionsDirDoesNotMatch(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, sh)
	sid := "02wMz5TxvEMoJEDTDGOTil"

	// Write a real transcript in an outside sessions dir.
	outside := t.TempDir()
	outsideSessions := filepath.Join(outside, "sessions")
	if err := os.MkdirAll(outsideSessions, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideSessions, sid+".transcript.jsonl"), []byte(`{"kind":"header"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Replace the bucket's sessions/ with a symlink to the outside dir.
	if err := os.RemoveAll(filepath.Join(bucket, "sessions")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSessions, filepath.Join(bucket, "sessions")); err != nil {
		t.Fatal(err)
	}

	// findBareIDBuckets should NOT count this as a match.
	currentFound, _, err := findBareIDBuckets(sid, bucket, sh)
	if err != nil {
		t.Fatal(err)
	}
	if currentFound {
		t.Fatal("findBareIDBuckets counted a symlinked sessions/ dir as a match; should skip it")
	}
}

// TestEnumerateBuckets_SymlinkedEvenerAncestorRejected asserts that
// enumerateBuckets does not return buckets reached through a symlinked
// stateHome/evener ancestor. filepath.Glob follows the symlinked prefix, and
// os.Lstat checks only the final bucket component — so a symlinked evener/
// (a plausible state-dir relocation) lets enumeration surface buckets whose
// refs read_transcript then REJECTS with "traverses a symlink", breaking the
// find-must-not-return-refs-read-rejects invariant. enumerateBuckets must
// Lstat stateHome/evener and stateHome/evener/projects and refuse to enumerate
// when either is a symlink.
func TestEnumerateBuckets_SymlinkedEvenerAncestorRejected(t *testing.T) {
	t.Parallel()
	// Real state home with a normal bucket.
	realHome := t.TempDir()
	projectsDir := filepath.Join(realHome, "evener", "projects")
	normalBucket := filepath.Join(projectsDir, "test-0123456789")
	if err := os.MkdirAll(filepath.Join(normalBucket, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Symlink evener/ to the real evener/ dir, simulating a state-dir
	// relocation where ~/.local/state/evener itself is a symlink.
	linkHome := t.TempDir()
	if err := os.Symlink(filepath.Join(realHome, "evener"), filepath.Join(linkHome, "evener")); err != nil {
		t.Fatal(err)
	}

	// enumerateBuckets through the symlinked evener/ ancestor must return
	// errSymlinkedLayoutPrefix, not nil — so find can surface the refusal.
	buckets, err := enumerateBuckets(linkHome)
	if !errors.Is(err, errSymlinkedLayoutPrefix) {
		t.Fatalf("enumerateBuckets through symlinked evener/ ancestor: error = %v, want %v", err, errSymlinkedLayoutPrefix)
	}
	if len(buckets) != 0 {
		t.Fatalf("enumerateBuckets returned %d buckets through symlinked evener/ ancestor", len(buckets))
	}
}

// TestFind_SymlinkedEvenerAncestorOmitsSymlinkedBucketSession asserts the
// end-to-end invariant: find_session_transcripts with scope=all_projects does
// NOT return a session from a bucket reached through a symlinked evener/
// ancestor. The ref for such a session would be rejected by read_transcript,
// breaking the find-must-not-return-refs-read-rejects invariant.
func TestFind_SymlinkedEvenerAncestorOmitsSymlinkedBucketSession(t *testing.T) {
	t.Parallel()
	// Real state home with a sibling bucket containing a real session.
	realHome := t.TempDir()
	siblingID := "test-0123456789"
	siblingBucket := filepath.Join(realHome, "evener", "projects", siblingID)
	if err := os.MkdirAll(filepath.Join(siblingBucket, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	currentBucket := filepath.Join(realHome, "evener", "projects", "current-0123456789")
	if err := os.MkdirAll(filepath.Join(currentBucket, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Write a session in the sibling bucket.
	now := time.Now().UTC().Truncate(time.Second)
	transcripttest.SeedSessionSpec(t, siblingBucket, transcripttest.SessionSpec{
		ID:        "02wMz5Txv5aIxgf9yVdd0N",
		Name:      "symlinked ancestor session",
		UpdatedAt: now,
	}, "content")

	// Symlink evener/ to the real evener/ dir.
	linkHome := t.TempDir()
	if err := os.Symlink(filepath.Join(realHome, "evener"), filepath.Join(linkHome, "evener")); err != nil {
		t.Fatal(err)
	}
	linkedCurrent := filepath.Join(linkHome, "evener", "projects", "current-0123456789")

	deps := findHost{stateDir: linkedCurrent, sessionID: "02wMz5TxvEMoJEDTDGOTil"}
	// find with scope=all_projects must surface the symlinked prefix refusal
	// as an error, not silently return an empty result.
	_, err := deps.find(context.Background(), Request{Scope: scopeAllProjects})
	if err == nil {
		t.Fatal("find with scope=all_projects returned no error when the evener/ " +
			"ancestor is a symlink; the security refusal must be surfaced")
	}
}

// TestResolveTranscript_CurrentSessionSymlinkedEvenerAncestorRejected
// asserts that the current-session fast-path ("") rejects a transcript reached
// through a symlinked stateHome/evener ancestor. enumerateBuckets Lstats
// stateHome/evener and stateHome/evener/projects and refuses to enumerate when
// either is a symlink. But the current-session path uses
// SymlinkErrorDeep(p, currentStateDir) — rooted at the bucket, not the state
// home — so the layout ancestors (evener/, evener/projects/) are above the
// root and not checked. A symlinked evener/ (a plausible state-dir relocation
// where ~/.local/state/evener itself is a symlink) lets the current bucket
// resolve through it while sibling reads and explicit proj: refs are
// rejected — an inconsistency. The current-bucket path must validate the same
// layout prefix as enumerateBuckets.
func TestResolveTranscript_CurrentSessionSymlinkedEvenerAncestorRejected(t *testing.T) {
	t.Parallel()
	// Real state home with a bucket and transcript.
	realHome := t.TempDir()
	bucket := filepath.Join(realHome, "evener", "projects", "test-0123456789")
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	sid := "02wMz5TxvEMoJEDTDGOTil"
	transcripttest.WriteTranscript(t, bucket, sid)

	// Symlink evener/ in a separate home — evener/ itself is a symlink within
	// the state root, not an ancestor above it (the symlinked-ancestor test
	// above covers that case).
	linkHome := t.TempDir()
	if err := os.Symlink(filepath.Join(realHome, "evener"), filepath.Join(linkHome, "evener")); err != nil {
		t.Fatal(err)
	}
	linkedBucket := filepath.Join(linkHome, "evener", "projects", "test-0123456789")

	// The current-session fast-path should reject because evener/ is a symlink
	// within the state root. validateLayoutPrefix Lstats the evener/ ancestor
	// and rejects it, so the current-bucket path is consistent with sibling
	// reads and explicit proj: refs.
	_, _, err := Resolve("", linkedBucket, sid)
	if err == nil {
		t.Fatal("current-session fast-path resolved through symlinked evener/ ancestor; " +
			"evener/ is a symlink within the state root and must be rejected")
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected error mentioning symlink, got: %v", err)
	}

	// The local: ref path has the same root (bucketDir = currentStateDir) and
	// the same gap — verify it too.
	_, _, err = Resolve("local:"+sid, linkedBucket, "02wMz5Txv9yYdSRJat13MZ")
	if err == nil {
		t.Fatal("local: ref resolved through symlinked evener/ ancestor; " +
			"evener/ is a symlink within the state root and must be rejected")
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected error mentioning symlink for local: ref, got: %v", err)
	}
}

// TestTranscriptExists_SymlinkedSessionsDirReturnsFalse asserts that
// transcriptExists returns false when the sessions/ directory is a symlink
// pointing outside the state root. transcriptExists uses filecheck.SymlinkErrorDeep
// (rooted at the bucket dir) to walk every path component with Lstat,
// including sessions/, then Lstats the final file. A symlinked sessions/ is
// detected by the component walk and the file behind it is rejected —
// transcriptExists independently validates the path, so a future caller
// that bypasses collectCandidates' guard is still safe.
func TestTranscriptExists_SymlinkedSessionsDirReturnsFalse(t *testing.T) {
	t.Parallel()
	bucket := transcripttest.NewBucket(t)
	sid := "02wMz5TxvEMoJEDTDGOTil"

	// Write a real transcript in an outside sessions dir.
	outside := t.TempDir()
	outsideSessions := filepath.Join(outside, "sessions")
	if err := os.MkdirAll(outsideSessions, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideSessions, sid+".transcript.jsonl"),
		[]byte(`{"kind":"header"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Replace the bucket's sessions/ with a symlink to the outside dir.
	if err := os.RemoveAll(filepath.Join(bucket, "sessions")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSessions, filepath.Join(bucket, "sessions")); err != nil {
		t.Fatal(err)
	}

	// transcriptExists should return false — sessions/ is a symlink pointing
	// outside the state root. The filecheck.SymlinkErrorDeep component walk detects the
	// symlinked sessions/ and rejects the path.
	if transcriptExists(bucket, sid) {
		t.Fatal("transcriptExists returned true for a file through a symlinked sessions/; " +
			"should return false because sessions/ is a symlink")
	}
}

// TestResolveTranscript_SymlinkedCurrentBucketDirRejected asserts that
// Resolve rejects a current-bucket path when the bucket dir itself
// (not just an ancestor) is a symlink. SymlinkErrorDeep(path, bucketDir)
// walks components between root (exclusive) and path (inclusive), so a
// symlinked bucket dir — the root — is never Lstat'd. validateLayoutPrefix
// checks only the evener/ and evener/projects/ ancestors, not the bucket dir
// itself. A symlinked bucket dir could point outside the state root and
// expose transcripts from elsewhere; the current-bucket path must validate
// the bucket dir itself.
func TestResolveTranscript_SymlinkedCurrentBucketDirRejected(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, sh)
	sid := "02wMz5TxvEMoJEDTDGOTil"
	transcripttest.WriteTranscript(t, bucket, sid)

	// Move the real bucket dir to a temp location and replace it with a
	// symlink. The symlink points within the state root, but a symlinked
	// bucket dir is rejected regardless of target — it could point outside.
	realDir := filepath.Join(t.TempDir(), "real-bucket")
	if err := os.Rename(bucket, realDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, bucket); err != nil {
		t.Fatal(err)
	}

	// The current-session fast-path should reject — the bucket dir itself
	// is a symlink. validateLayoutPrefix now Lstats the bucket dir and
	// filecheck.SymlinkErrorDeep excludes it as the root, so the bucket-dir check
	// closes the gap.
	_, _, err := Resolve("", bucket, sid)
	if err == nil {
		t.Fatal("Resolve current-session resolved through a " +
			"symlinked bucket dir; the bucket dir itself is a symlink and " +
			"must be rejected")
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected error mentioning symlink, got: %v", err)
	}

	// The bare-ID path should not produce a match in the symlinked bucket.
	// existsNonSymlink now Lstats the bucket dir, so a symlinked bucket
	// is rejected before the match set is built.
	_, _, err = Resolve(sid, bucket, "02wMz5Txv9yYdSRJat13MZ")
	if err == nil {
		t.Fatal("Resolve bare-ID resolved through a symlinked " +
			"bucket dir; the bucket dir must not produce a match")
	}
}

// TestFind_SymlinkedEvenerPrefixSurfacesRefusal asserts that find with
// scope=all_projects surfaces a refusal when the evener/ layout prefix is a
// symlink — instead of silently returning an empty result. Pre-fix:
// enumerateBuckets returns (nil, nil) for both prefix-absent and
// prefix-is-symlink, so findBucketsWithEnumerate silently degrades to
// current_project and find returns an empty result, hiding the security
// refusal from the model.
func TestFind_SymlinkedEvenerPrefixSurfacesRefusal(t *testing.T) {
	t.Parallel()
	// Real state home with a sibling bucket containing a real session.
	realHome := t.TempDir()
	siblingID := "test-0123456789"
	siblingBucket := filepath.Join(realHome, "evener", "projects", siblingID)
	if err := os.MkdirAll(filepath.Join(siblingBucket, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	currentBucket := filepath.Join(realHome, "evener", "projects", "current-0123456789")
	if err := os.MkdirAll(filepath.Join(currentBucket, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Write a session in the sibling bucket so there are real sessions to find.
	now := time.Now().UTC().Truncate(time.Second)
	transcripttest.SeedSessionSpec(t, siblingBucket, transcripttest.SessionSpec{
		ID:        "02wMz5Txv5aIxgf9yVdd0N",
		Name:      "sibling session",
		UpdatedAt: now,
	}, "content")

	// Symlink evener/ to the real evener/ dir.
	linkHome := t.TempDir()
	if err := os.Symlink(filepath.Join(realHome, "evener"), filepath.Join(linkHome, "evener")); err != nil {
		t.Fatal(err)
	}
	linkedCurrent := filepath.Join(linkHome, "evener", "projects", "current-0123456789")

	deps := findHost{stateDir: linkedCurrent, sessionID: "02wMz5TxvEMoJEDTDGOTil"}
	// find with scope=all_projects must surface the refusal as an error,
	// not silently return an empty result.
	_, err := deps.find(context.Background(), Request{Scope: scopeAllProjects})
	if err == nil {
		t.Fatal("find with scope=all_projects returned no error when the evener/ " +
			"prefix is a symlink; the security refusal must be surfaced, not hidden " +
			"behind an empty result")
	}
}

// TestFind_SiblingBucketDuplicateNotIsCurrent asserts the F1 invariant: when a
// sibling bucket contains a session with the same ID as the current session,
// the sibling record must NOT get IsCurrent=true, and must NOT receive the
// live TurnCount/UpdatedAt overlay from currentMeta. Only the current-bucket
// record (projectID == "") with the matching ID gets both.
func TestFind_SiblingBucketDuplicateNotIsCurrent(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	currentBucket := transcripttest.NewBucketUnder(t, sh)
	siblingBucket := transcripttest.NewBucketUnder(t, sh)
	sid := "02wMz5TxvEMoJEDTDGOTil"
	now := time.Now().UTC().Truncate(time.Second)

	// Write the same session ID in both buckets. The current bucket has
	// stale on-disk meta (turnCount 0); currentMeta supplies the live count
	// (turnCount 5). The sibling bucket has its own meta (turnCount 99).
	transcripttest.SeedSessionSpec(t, currentBucket, transcripttest.SessionSpec{
		ID:        sid,
		Name:      "current session",
		UpdatedAt: now,
		TurnCount: 0,
	}, "current content")
	transcripttest.SeedSessionSpec(t, siblingBucket, transcripttest.SessionSpec{
		ID:        sid,
		Name:      "sibling duplicate",
		UpdatedAt: now.Add(-time.Minute), // older so it sorts before current
		TurnCount: 99,
	}, "sibling content")

	deps := findHost{
		stateDir:  currentBucket,
		sessionID: sid,
		currentMeta: func() schema.SessionMeta {
			return schema.SessionMeta{ID: sid, Name: "current session", TurnCount: 5, UpdatedAt: now}
		},
	}

	matches := matchesFromEnvelope(t, decodeEnvelope(t, marshalFind(t, deps,
		Request{Scope: scopeAllProjects})))

	var current, sibling map[string]any
	for _, m := range matches {
		title, _ := m["title"].(string)
		switch title {
		case "current session":
			current = m
		case "sibling duplicate":
			sibling = m
		}
	}
	if current == nil {
		t.Fatalf("current-bucket record not found in matches: %v", matches)
	}
	if sibling == nil {
		t.Fatalf("sibling-bucket duplicate not found in matches: %v", matches)
	}

	// Current-bucket record: IsCurrent=true, live TurnCount overlay (5, not 0).
	if current["is_current"] != true {
		t.Errorf("current-bucket record is_current = %v, want true", current["is_current"])
	}
	if got := current["approx_turns"]; got != float64(5) {
		t.Errorf("current-bucket record approx_turns = %v, want 5 (live overlay, not stale disk 0)", got)
	}

	// Sibling-bucket duplicate: IsCurrent=false, NO live overlay (99, not 5).
	if sibling["is_current"] == true {
		t.Error("sibling-bucket duplicate got is_current=true; only the current bucket + matching ID should be current")
	}
	if got := sibling["approx_turns"]; got != float64(99) {
		t.Errorf("sibling-bucket duplicate approx_turns = %v, want 99 (its own meta, not the live overlay 5)", got)
	}
}

// --- FU3 round 12: RED tests for L4 (prefix Lstat error propagation) ---

// TestEnumerateBuckets_NonErrNotExistPrefixLstatPropagates (FU3 round 12, L4)
// asserts enumerateBuckets propagates a non-ErrNotExist Lstat error on the
// layout prefix instead of silently degrading to "no buckets". Pre-fix, every
// Lstat error was masked as a miss (info == nil → return nil, nil). Post-fix,
// only os.ErrNotExist is a miss; any other Lstat error is wrapped and returned.
// The fixture makes <stateHome>/evener a regular FILE so Lstat of
// <stateHome>/evener/projects returns ENOTDIR (a non-ErrNotExist error):
// evener exists (first prefix Lstat succeeds, not a symlink) but is not a
// directory, so the second prefix Lstat cannot traverse through it.
func TestEnumerateBuckets_NonErrNotExistPrefixLstatPropagates(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	// Make evener/ a regular file: Lstat of evener/ succeeds (not a symlink),
	// but Lstat of evener/projects returns ENOTDIR (evener is not a directory).
	if err := os.WriteFile(filepath.Join(sh, "evener"), []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := enumerateBuckets(sh)
	if err == nil {
		t.Fatal("enumerateBuckets masked a non-ErrNotExist prefix Lstat error as absent (nil, nil); expected a propagated error")
	}
	if !strings.Contains(err.Error(), "stat prefix") {
		t.Fatalf("expected error wrapping the prefix Lstat failure ('stat prefix'), got: %v", err)
	}
}

// TestValidateLayoutPrefix_NonErrNotExistPrefixLstatPropagates (FU3 round 12, L4)
// asserts validateLayoutPrefix propagates a non-ErrNotExist Lstat error on the
// layout prefix instead of silently degrading to "prefix OK". Same ENOTDIR
// fixture as the enumerateBuckets test: <stateHome>/evener is a regular file,
// so Lstat of <stateHome>/evener/projects returns ENOTDIR.
func TestValidateLayoutPrefix_NonErrNotExistPrefixLstatPropagates(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	if err := os.WriteFile(filepath.Join(sh, "evener"), []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	// stateDir needs the right path shape for stateHomeFor to resolve, but it
	// does not need to exist (validateLayoutPrefix Lstats it first; a missing
	// stateDir is not a symlink and not an error for the prefix check).
	stateDir := filepath.Join(sh, "evener", "projects", "test-0000000001")
	err := ValidateLayoutPrefix(stateDir)
	if err == nil {
		t.Fatal("validateLayoutPrefix masked a non-ErrNotExist prefix Lstat error as OK (nil); expected a propagated error")
	}
	if !strings.Contains(err.Error(), "stat layout prefix") {
		t.Fatalf("expected error wrapping the prefix Lstat failure ('stat layout prefix'), got: %v", err)
	}
}

// --- FU3 round 12: RED test for L5 (current_project scope symlink refusal) ---

// TestFindBucketsWithEnumerate_CurrentProjectSymlinkedPrefixRefused (FU3 round 12,
// L5) asserts findBucketsWithEnumerate refuses a symlinked evener/ layout prefix
// for the current_project scope, not just all_projects. Pre-fix, the
// current_project fast path returned the bucket unvalidated, so find reported
// "No matching sessions" while read_transcript and all_projects surfaced the
// explicit symlink refusal — an inconsistency. Post-fix, validateLayoutPrefix is
// called before returning the current bucket, so all three paths agree.
func TestFindBucketsWithEnumerate_CurrentProjectSymlinkedPrefixRefused(t *testing.T) {
	t.Parallel()
	// Real state home with a bucket and sessions dir.
	realHome := t.TempDir()
	realBucket := filepath.Join(realHome, "evener", "projects", "test-0123456789")
	if err := os.MkdirAll(filepath.Join(realBucket, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Symlink evener/ in a separate home — evener/ itself is a symlink within
	// the state root, not an ancestor above it.
	linkHome := t.TempDir()
	if err := os.Symlink(filepath.Join(realHome, "evener"), filepath.Join(linkHome, "evener")); err != nil {
		t.Fatal(err)
	}
	linkedCurrent := filepath.Join(linkHome, "evener", "projects", "test-0123456789")

	_, _, err := findBucketsWithEnumerate(linkedCurrent, scopeCurrentProject, enumerateBuckets)
	if err == nil {
		t.Fatal("findBucketsWithEnumerate returned no error for current_project scope " +
			"with a symlinked evener/ prefix; the security refusal must be surfaced")
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected error mentioning symlink, got: %v", err)
	}
}

// TestFindBucketsWithEnumerate_FlatAllProjectsSymlinkedStateDirRefused (FU3
// round 13, L3) asserts findBucketsWithEnumerate refuses a symlinked flat
// state dir on the all_projects path. Pre-fix, the sh=="" (flat layout)
// early return for all_projects returned the current bucket without calling
// validateLayoutPrefix — unlike the non-all_projects branch (which validates)
// and the in-layout all_projects branch (which validates via enumerateBuckets).
// Against a symlinked flat --state-dir, find_session_transcripts(scope=
// "all_projects") reported "No matching sessions" instead of surfacing the
// symlink refusal. Post-fix, ValidateLayoutPrefix(currentStateDir) is called
// before the flat all_projects return, so the Lstat of the bucket dir itself
// catches the symlink.
func TestFindBucketsWithEnumerate_FlatAllProjectsSymlinkedStateDirRefused(t *testing.T) {
	t.Parallel()
	// Create a real flat state dir with a sessions subdir.
	realDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(realDir, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Create a symlink to the real dir — the state dir itself is a symlink.
	linkDir := filepath.Join(t.TempDir(), "linked-state-dir")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}

	// findBucketsWithEnumerate with all_projects on a flat symlinked state dir
	// must refuse — not silently return the bucket (which find would then
	// report as "No matching sessions").
	_, _, err := findBucketsWithEnumerate(linkDir, scopeAllProjects, enumerateBuckets)
	if err == nil {
		t.Fatal("findBucketsWithEnumerate returned no error for all_projects scope " +
			"with a symlinked flat state dir; the security refusal must be surfaced")
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected error mentioning symlink, got: %v", err)
	}
}

// --- FU3 round 13: RED tests for L4 (parentBucketAndID symlinked layout) ---

// TestParentBucketAndID_CurrentSymlinkedLayoutRefused (FU3 round 13, L4)
// asserts parentBucketAndID refuses a symlinked layout prefix for the
// ""/"current" selector. Pre-fix, parentBucketAndID returned currentStateDir
// unvalidated; collectCandidates' currentPrefixOK guard then silently dropped
// the bucket, so children_of:"current" on a symlinked layout reported "No
// matching sessions" instead of surfacing the refusal. Post-fix,
// validateLayoutPrefix is called before the return, matching Resolve.
func TestParentBucketAndID_CurrentSymlinkedLayoutRefused(t *testing.T) {
	t.Parallel()
	// Real state home with a bucket and sessions dir.
	realHome := t.TempDir()
	realBucket := filepath.Join(realHome, "evener", "projects", "test-0123456789")
	if err := os.MkdirAll(filepath.Join(realBucket, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Symlink evener/ in a separate home.
	linkHome := t.TempDir()
	if err := os.Symlink(filepath.Join(realHome, "evener"), filepath.Join(linkHome, "evener")); err != nil {
		t.Fatal(err)
	}
	linkedCurrent := filepath.Join(linkHome, "evener", "projects", "test-0123456789")

	_, _, _, err := parentBucketAndID("", linkedCurrent, "02wMz5TxvEMoJEDTDGOTil")
	if err == nil {
		t.Fatal("parentBucketAndID returned no error for \"\" selector with a " +
			"symlinked evener/ prefix; the security refusal must be surfaced")
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected error mentioning symlink, got: %v", err)
	}

	// Same for "current" selector.
	_, _, _, err = parentBucketAndID("current", linkedCurrent, "02wMz5TxvEMoJEDTDGOTil")
	if err == nil {
		t.Fatal("parentBucketAndID returned no error for \"current\" selector with " +
			"a symlinked evener/ prefix; the security refusal must be surfaced")
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected error mentioning symlink, got: %v", err)
	}
}

// TestParentBucketAndID_LocalRefSymlinkedLayoutRefused (FU3 round 13, L4)
// asserts parentBucketAndID refuses a symlinked layout prefix for the
// "local:<id>" selector. Pre-fix, the local: path returned currentStateDir
// unvalidated; collectCandidates silently dropped the bucket, so
// children_of:"local:<id>" on a symlinked layout reported "No matching sessions".
func TestParentBucketAndID_LocalRefSymlinkedLayoutRefused(t *testing.T) {
	t.Parallel()
	// Real state home with a bucket and sessions dir.
	realHome := t.TempDir()
	realBucket := filepath.Join(realHome, "evener", "projects", "test-0123456789")
	if err := os.MkdirAll(filepath.Join(realBucket, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Symlink evener/ in a separate home.
	linkHome := t.TempDir()
	if err := os.Symlink(filepath.Join(realHome, "evener"), filepath.Join(linkHome, "evener")); err != nil {
		t.Fatal(err)
	}
	linkedCurrent := filepath.Join(linkHome, "evener", "projects", "test-0123456789")

	_, _, _, err := parentBucketAndID("local:02wMz5TxvEMoJEDTDGOTil", linkedCurrent, "02wMz5Txv2enqVTitaig6F")
	if err == nil {
		t.Fatal("parentBucketAndID returned no error for local: selector with a " +
			"symlinked evener/ prefix; the security refusal must be surfaced")
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected error mentioning symlink, got: %v", err)
	}
}

// TestParentBucketAndID_FlatBareIDSymlinkedStateDirRefused (FU3 round 13, L4)
// asserts parentBucketAndID refuses a symlinked flat state dir for a bare-ID
// selector that falls through to the current bucket. Pre-fix, the flat-layout
// and zero-match paths returned currentStateDir unvalidated; collectCandidates
// silently dropped the bucket, so children_of:"<bare-id>" on a symlinked flat
// layout reported "No matching sessions".
func TestParentBucketAndID_FlatBareIDSymlinkedStateDirRefused(t *testing.T) {
	t.Parallel()
	// Create a real flat state dir with a sessions subdir.
	realDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(realDir, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Symlink to the real dir — the state dir itself is a symlink.
	linkDir := filepath.Join(t.TempDir(), "linked-state-dir")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}

	// Bare ID not found in any bucket (flat layout, no siblings): zero-match
	// fallback returns currentStateDir, which must be validated.
	_, _, _, err := parentBucketAndID("02wMz5Txv5aIxgf9yVdd0N", linkDir, "02wMz5Txv2enqVTitaig6F")
	if err == nil {
		t.Fatal("parentBucketAndID returned no error for bare-ID selector with a " +
			"symlinked flat state dir; the security refusal must be surfaced")
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected error mentioning symlink, got: %v", err)
	}
}

// TestFind_LegacyBucketSessionInAllProjects verifies that find_session_transcripts
// with scope=all_projects includes sessions from legacy-named buckets. The ref
// for a legacy-bucket session must be absent. Normal
// buckets' sessions must still appear with valid, round-tripping refs.
func TestFind_LegacyBucketSessionInAllProjects(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	current := transcripttest.NewBucketUnder(t, sh)
	// "0123456789abcdef": no readable-portion/suffix split, so
	// identifier.ValidateProjectID rejects it.
	legacy := filepath.Join(sh, "evener", "projects", "0123456789abcdef")

	now := time.Now().UTC().Truncate(time.Second)

	// Session in the legacy bucket.
	transcripttest.SeedSessionSpec(t, legacy, transcripttest.SessionSpec{
		ID:        "02wMz5Txv5aIxgf9yVdd0N",
		Name:      "legacy bucket session",
		UpdatedAt: now,
	}, "legacy content")

	// Session in a normal sibling bucket.
	normalSibling := transcripttest.NewBucketUnder(t, sh)
	transcripttest.SeedSessionSpec(t, normalSibling, transcripttest.SessionSpec{
		ID:        "02wMz5Txv9yYdSRJat13MZ",
		Name:      "normal sibling session",
		UpdatedAt: now.Add(-time.Minute),
	}, "normal content")

	deps := findHost{stateDir: current, sessionID: "02wMz5TxvEMoJEDTDGOTil"}
	matches := matchesFromEnvelope(t, decodeEnvelope(t, marshalFind(t, deps,
		Request{Scope: scopeAllProjects})))

	// Find the legacy and normal matches by title.
	var legacyMatch, normalMatch map[string]any
	for _, m := range matches {
		title, _ := m["title"].(string)
		if title == "legacy bucket session" {
			legacyMatch = m
		}
		if title == "normal sibling session" {
			normalMatch = m
		}
	}

	if legacyMatch == nil {
		t.Fatalf("legacy bucket session not found in all_projects results; got %d matches", len(matches))
	}
	if normalMatch == nil {
		t.Fatalf("normal sibling session not found in all_projects results; got %d matches", len(matches))
	}

	if ref, ok := legacyMatch["transcript_ref"]; ok {
		t.Fatalf("transcript_ref = %q for a bucket no ref can name, want the field absent", ref)
	}

	// Normal-bucket ref must round-trip and be non-empty.
	normalRef, _ := normalMatch["transcript_ref"].(string)
	if normalRef == "" {
		t.Fatal("normal sibling ref is empty; expected a valid ref")
	}
	projectID, sessionID, decErr := DecodeRef(normalRef)
	if decErr != nil {
		t.Fatalf("normal ref %q does not parse: %v", normalRef, decErr)
	}
	if err := identifier.ValidateProjectID(projectID); err != nil {
		t.Fatalf("normal ref %q names project %q which ValidateProjectID rejects: %v", normalRef, projectID, err)
	}
	if sessionID != "02wMz5Txv9yYdSRJat13MZ" {
		t.Fatalf("normal ref session = %q, want %q", sessionID, "02wMz5Txv9yYdSRJat13MZ")
	}
	if projectID != filepath.Base(normalSibling) {
		t.Fatalf("normal ref project = %q, want %q", projectID, filepath.Base(normalSibling))
	}
}

// TestTranscriptExists_SymlinkedCurrentBucketDirReturnsFalse asserts that
// transcriptExists returns false when the bucket dir itself is a symlink.
// transcriptExists now Lstats the bucket dir before calling
// SymlinkErrorDeep(path, bucketDir), which is rooted at the bucket dir and
// does not Lstat it. A symlinked bucket dir could point outside the state
// root; the Lstat guard ensures transcriptExists and findBareIDBuckets
// independently validate the bucket dir.
func TestTranscriptExists_SymlinkedCurrentBucketDirReturnsFalse(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, sh)
	sid := "02wMz5TxvEMoJEDTDGOTil"
	transcripttest.WriteTranscript(t, bucket, sid)

	// Move the real bucket dir and replace it with a symlink.
	realDir := filepath.Join(t.TempDir(), "real-bucket")
	if err := os.Rename(bucket, realDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, bucket); err != nil {
		t.Fatal(err)
	}

	// transcriptExists should return false — the bucket dir is a symlink.
	if transcriptExists(bucket, sid) {
		t.Fatal("transcriptExists returned true for a transcript behind a " +
			"symlinked bucket dir; should return false")
	}

	// findBareIDBuckets should not count the symlinked bucket as a match.
	currentFound, _, err := findBareIDBuckets(sid, bucket, sh)
	if err != nil {
		t.Fatal(err)
	}
	if currentFound {
		t.Fatal("findBareIDBuckets counted a symlinked bucket dir as a " +
			"match; should skip it")
	}
}

func TestResolveTranscript_CurrentInvalidSessionID(t *testing.T) {
	t.Parallel()
	if _, _, err := Resolve("", t.TempDir(), "../escaped"); err == nil {
		t.Fatal("expected error for invalid session ID")
	}
}

func TestResolveTranscript_CurrentSessionBeforeFileExists(t *testing.T) {
	t.Parallel()
	const sid = "02wMz5Txv2enqVTitaig6F"
	path, ref, err := Resolve("", t.TempDir(), sid)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.HasSuffix(path, sid+".transcript.jsonl") {
		t.Fatalf("path = %q", path)
	}
	if ref != "local:"+sid {
		t.Fatalf("ref = %q, want local:%s", ref, sid)
	}
}

func TestEnumerateBuckets_RejectsMalformedGlobRoot(t *testing.T) {
	t.Parallel()
	if _, err := enumerateBuckets("["); err == nil {
		t.Fatal("enumerateBuckets accepted a malformed glob root")
	} else if !errors.Is(err, filepath.ErrBadPattern) {
		t.Fatalf("enumerateBuckets(\"[\") error = %v, want filepath.ErrBadPattern", err)
	}
}

func TestParentBucketAndID(t *testing.T) {
	t.Parallel()

	t.Run("current invalid session ID", func(t *testing.T) {
		t.Parallel()
		if _, _, _, err := parentBucketAndID("", t.TempDir(), "../escaped"); err == nil {
			t.Fatal("expected error for invalid session ID")
		}
	})

	t.Run("legacy-named bucket succeeds", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "evener", "projects", "bad project")
		bucket, id, scope, err := parentBucketAndID("", dir, "02wMz5Txv2enqVTitaig6F")
		if err != nil {
			t.Fatalf("unexpected error for legacy-named bucket: %v", err)
		}
		if bucket != dir || id != "02wMz5Txv2enqVTitaig6F" || scope != scopeCurrentProject {
			t.Fatalf("bucket=%q id=%q scope=%q, want %q %q %q", bucket, id, scope, dir, "02wMz5Txv2enqVTitaig6F", scopeCurrentProject)
		}
	})

	t.Run("bare valid ID on flat dir", func(t *testing.T) {
		t.Parallel()
		bucket, id, scope, err := parentBucketAndID("02wMz5Txv5aIxgf9yVdd0N", "/state/dir", "02wMz5TxvEMoJEDTDGOTil")
		if err != nil {
			t.Fatalf("err: %v", err)
		}
		if bucket != "/state/dir" || id != "02wMz5Txv5aIxgf9yVdd0N" || scope != scopeCurrentProject {
			t.Fatalf("got (%q,%q,%q)", bucket, id, scope)
		}
	})
}

const (
	selectorCurrentProject = "project-a-0123456789"
	selectorOtherProject   = "project-b-0123456789"
)

// selectorLayout is a state home holding two project buckets: the current one
// with a current, a local, and a shared session, and another one with a remote
// and a shared session. The shared session therefore exists in both buckets.
type selectorLayout struct {
	root                                          string
	current, other                                string
	currentSession, local, shared, remote, absent string
}

func newSelectorLayout(t *testing.T) selectorLayout {
	t.Helper()
	l := selectorLayout{
		root:           t.TempDir(),
		currentSession: identifier.MustNewSessionID(),
		local:          identifier.MustNewSessionID(),
		shared:         identifier.MustNewSessionID(),
		remote:         identifier.MustNewSessionID(),
		absent:         identifier.MustNewSessionID(),
	}
	l.current = filepath.Join(l.root, "evener", "projects", selectorCurrentProject)
	l.other = filepath.Join(l.root, "evener", "projects", selectorOtherProject)
	for bucket, ids := range map[string][]string{
		l.current: {l.currentSession, l.local, l.shared},
		l.other:   {l.remote, l.shared},
	} {
		for _, id := range ids {
			writeSelectorTranscript(t, bucket, id)
		}
	}
	if err := os.WriteFile(filepath.Join(l.root, "evener", "projects", "not-a-dir"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	return l
}

func writeSelectorTranscript(t *testing.T, bucket, id string) {
	t.Helper()
	path := schema.SessionTranscriptPath(bucket, id)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"kind":"header","format_version":2,"session_id":"`+id+`"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestResolveTranscriptSelectors(t *testing.T) {
	l := newSelectorLayout(t)
	for _, tc := range []struct {
		selector          string
		wantPath, wantRef string
		wantErr           bool
	}{
		{"", schema.SessionTranscriptPath(l.current, l.currentSession), bucketref.RefFor("", l.currentSession), false},
		{"current", schema.SessionTranscriptPath(l.current, l.currentSession), bucketref.RefFor("", l.currentSession), false},
		{"local:" + l.local, schema.SessionTranscriptPath(l.current, l.local), bucketref.RefFor("", l.local), false},
		{"proj:" + selectorOtherProject + ":" + l.remote, schema.SessionTranscriptPath(l.other, l.remote), bucketref.RefFor(selectorOtherProject, l.remote), false},
		{"local:" + l.absent, "", "", true},
		{"proj:" + selectorOtherProject + ":" + l.absent, "", "", true},
		{"proj:legacyproject:" + l.remote, "", "", true},
		{"proj:../bad:" + l.remote, "", "", true},
		{l.local, schema.SessionTranscriptPath(l.current, l.local), bucketref.RefFor("", l.local), false},
		{l.remote, schema.SessionTranscriptPath(l.other, l.remote), bucketref.RefFor(selectorOtherProject, l.remote), false},
		{l.shared, "", "", true},
		{l.absent, "", "", true},
		{"../bad", "", "", true},
		{"bad token", "", "", true},
		{"local:", "", "", true},
	} {
		path, ref, err := Resolve(tc.selector, l.current, l.currentSession)
		if (err != nil) != tc.wantErr {
			t.Errorf("Resolve(%q) err = %v, wantErr %v", tc.selector, err, tc.wantErr)
			continue
		}
		if err == nil && (path != tc.wantPath || ref != tc.wantRef) {
			t.Errorf("Resolve(%q) = %q, %q, want %q, %q", tc.selector, path, ref, tc.wantPath, tc.wantRef)
		}
	}

	flat := filepath.Join(l.root, "flat")
	if _, _, err := Resolve("proj:"+selectorOtherProject+":"+l.remote, flat, l.currentSession); err == nil {
		t.Error("a project ref resolved from a flat state dir")
	}
}

// A failure to enumerate the project buckets is the failure reported for a
// bare session ID, not "unknown session".
func TestResolveTranscriptReportsABucketEnumerationFailure(t *testing.T) {
	l := newSelectorLayout(t)
	old := transcriptBucketGlob
	t.Cleanup(func() { transcriptBucketGlob = old })
	globErr := errors.New("glob failure")
	transcriptBucketGlob = func(string) ([]string, error) { return nil, globErr }
	if _, _, err := Resolve(l.absent, l.current, l.currentSession); !errors.Is(err, globErr) {
		t.Fatalf("error = %v, want the enumeration failure", err)
	}
}

func TestParentBucketAndIDSelectors(t *testing.T) {
	l := newSelectorLayout(t)
	flat := filepath.Join(l.root, "flat")
	for _, tc := range []struct {
		selector                      string
		flat                          bool
		wantBucket, wantID, wantScope string
		wantErr                       bool
	}{
		{"", false, l.current, l.currentSession, scopeCurrentProject, false},
		{"current", false, l.current, l.currentSession, scopeCurrentProject, false},
		{"local:" + l.local, false, l.current, l.local, scopeCurrentProject, false},
		{"local:" + l.local, true, flat, l.local, scopeCurrentProject, false},
		{"proj:" + selectorOtherProject + ":" + l.local, false, l.other, l.local, scopeAllProjects, false},
		{l.local, false, l.current, l.local, scopeCurrentProject, false},
		{l.absent, false, l.current, l.absent, scopeCurrentProject, false},
		{l.remote, false, l.other, l.remote, scopeAllProjects, false},
		{l.shared, false, "", "", "", true},
		{"bad token", false, "", "", "", true},
		{"local:", false, "", "", "", true},
		{"local:not-a-session-id", false, "", "", "", true},
		{"proj:legacyproject:" + l.local, false, "", "", "", true},
		{"proj:" + selectorOtherProject + ":" + l.local, true, "", "", "", true},
	} {
		dir := l.current
		if tc.flat {
			dir = flat
		}
		bucket, id, scope, err := parentBucketAndID(tc.selector, dir, l.currentSession)
		if (err != nil) != tc.wantErr {
			t.Errorf("parentBucketAndID(%q, flat=%v) err = %v, wantErr %v", tc.selector, tc.flat, err, tc.wantErr)
			continue
		}
		if err == nil && (bucket != tc.wantBucket || id != tc.wantID || scope != tc.wantScope) {
			t.Errorf("parentBucketAndID(%q) = %q, %q, %q, want %q, %q, %q", tc.selector, bucket, id, scope, tc.wantBucket, tc.wantID, tc.wantScope)
		}
	}
}

func TestParentBucketAndIDReportsABucketEnumerationFailure(t *testing.T) {
	l := newSelectorLayout(t)
	old := transcriptBucketGlob
	t.Cleanup(func() { transcriptBucketGlob = old })
	globErr := errors.New("glob failure")
	transcriptBucketGlob = func(string) ([]string, error) { return nil, globErr }
	if _, _, _, err := parentBucketAndID(l.absent, l.current, l.currentSession); !errors.Is(err, globErr) {
		t.Fatalf("error = %v, want the enumeration failure", err)
	}
}

func TestBucketLayoutHelpers(t *testing.T) {
	l := newSelectorLayout(t)
	if got := userdirs.StateHomeForBucketDir(l.current); got != l.root {
		t.Errorf("stateHomeFor = %q, want %q", got, l.root)
	}
	for _, malformed := range []string{filepath.Join(l.root, "flat"), filepath.Join(l.root, "other", "projects", "x")} {
		if got := userdirs.StateHomeForBucketDir(malformed); got != "" {
			t.Errorf("userdirs.StateHomeForBucketDir(%q) = %q, want none", malformed, got)
		}
	}
	if err := os.WriteFile(filepath.Join(l.root, "evener", "projects", "notadir"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	buckets, err := enumerateBuckets(l.root)
	if err != nil || len(buckets) != 2 {
		t.Errorf("enumerateBuckets = %v, %v, want only the two project directories", buckets, err)
	}
	if _, err := enumerateBuckets("["); err == nil {
		t.Error("enumerateBuckets accepted a malformed glob root")
	}
}
