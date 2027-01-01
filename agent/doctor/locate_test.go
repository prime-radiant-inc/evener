package doctor

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
)

func TestLocate_StateHomeLayout(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeSession(t, bucket, sidA)

	got, err := Locate(base, sidA)
	if err != nil {
		t.Fatalf("Locate: %v", err)
	}
	for _, tc := range []struct {
		name string
		got  string
		want string
	}{
		{"TranscriptPath", got.TranscriptPath, filepath.Join(bucket, "sessions", sidA+".transcript.jsonl")},
		{"APILogPath", got.APILogPath, filepath.Join(bucket, "sessions", sidA+".api.jsonl")},
		{"MetaPath", got.MetaPath, filepath.Join(bucket, "sessions", sidA+".meta.json")},
		// The jobs.jsonl SUBDIR form is the load-bearing §8 correction: it must never be
		// built by suffixing ".jobs.jsonl" onto the transcript path.
		{"JobsPath", got.JobsPath, filepath.Join(bucket, "sessions", sidA, "jobs.jsonl")},
		{"ProjectID", got.ProjectID, hash1},
		{"TranscriptRef", got.TranscriptRef, "proj:" + hash1 + ":" + sidA},
		// The client-mutation store is the artifact that proves whether a user's input
		// reached the daemon, so locate must name it. It sits in a bucket-level
		// mutations/ dir — a sibling of sessions/, not a file under it.
		{"MutationsPath", got.MutationsPath, filepath.Join(bucket, "mutations", sidA+".json")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.got != tc.want {
				t.Errorf("%s = %q, want %q", tc.name, tc.got, tc.want)
			}
		})
	}
}

func TestLocate_OverrideLayout_BareID(t *testing.T) {
	base := t.TempDir() // base IS the bucket (no evener/projects under it)
	writeSession(t, base, sidA)

	got, err := Locate(base, sidA)
	if err != nil {
		t.Fatalf("Locate: %v", err)
	}
	wantJobs := filepath.Join(base, "sessions", sidA, "jobs.jsonl")
	if got.JobsPath != wantJobs {
		t.Errorf("JobsPath = %q, want %q", got.JobsPath, wantJobs)
	}
	if got.ProjectID != "" {
		t.Errorf("ProjectID = %q, want empty in override layout", got.ProjectID)
	}
	if got.TranscriptRef != "local:"+sidA {
		t.Errorf("TranscriptRef = %q, want local:%s", got.TranscriptRef, sidA)
	}
}

func TestLocate_ProjRef(t *testing.T) {
	base := t.TempDir()
	writeSession(t, stateHomeBucket(base, hash1), sidA)

	got, err := Locate(base, "proj:"+hash1+":"+sidA)
	if err != nil {
		t.Fatalf("Locate: %v", err)
	}
	if got.ProjectID != hash1 || got.SessionID != sidA {
		t.Errorf("got projectID=%q sid=%q, want %q/%q", got.ProjectID, got.SessionID, hash1, sidA)
	}
}

func TestLocate_LocalRef(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeSession(t, bucket, sidA)

	got, err := Locate(base, "local:"+sidA)
	if err != nil {
		t.Fatalf("Locate: %v", err)
	}
	if got.SessionID != sidA {
		t.Errorf("SessionID = %q, want %q", got.SessionID, sidA)
	}
	// local:<sid> resolves by searching buckets; the session lives in a hashed
	// bucket so TranscriptRef must be the proj: form, not local:.
	if got.TranscriptRef != "proj:"+hash1+":"+sidA {
		t.Errorf("TranscriptRef = %q, want proj:%s:%s", got.TranscriptRef, hash1, sidA)
	}
	if got.ProjectID != hash1 {
		t.Errorf("ProjectID = %q, want %q", got.ProjectID, hash1)
	}
	wantJobs := filepath.Join(bucket, "sessions", sidA, "jobs.jsonl")
	if got.JobsPath != wantJobs {
		t.Errorf("JobsPath = %q, want %q", got.JobsPath, wantJobs)
	}
}

func TestLocate_AmbiguousBareID(t *testing.T) {
	base := t.TempDir()
	writeSession(t, stateHomeBucket(base, hash1), sidA)
	writeSession(t, stateHomeBucket(base, hash2), sidA) // same sid, two buckets

	_, err := Locate(base, sidA)
	if err == nil {
		t.Fatal("want ambiguity error, got nil")
	}
	if !strings.Contains(err.Error(), hash1) || !strings.Contains(err.Error(), hash2) {
		t.Errorf("ambiguity error should list both candidate buckets, got: %v", err)
	}
}

// A proj:<project-id>: ref disambiguates a sid that appears in multiple buckets.
func TestLocate_ProjRefDisambiguates(t *testing.T) {
	base := t.TempDir()
	writeSession(t, stateHomeBucket(base, hash1), sidA)
	writeSession(t, stateHomeBucket(base, hash2), sidA)

	got, err := Locate(base, "proj:"+hash2+":"+sidA)
	if err != nil {
		t.Fatalf("Locate: %v", err)
	}
	if got.ProjectID != hash2 {
		t.Errorf("ProjectID = %q, want %q", got.ProjectID, hash2)
	}
}

func TestLocate_NotFound(t *testing.T) {
	base := t.TempDir()
	writeSession(t, stateHomeBucket(base, hash1), sidA)

	_, err := Locate(base, sidB)
	if err == nil {
		t.Fatal("want not-found error, got nil")
	}
}

func TestLocate_RejectTraversal(t *testing.T) {
	base := t.TempDir()
	for _, bad := range []string{"../etc", "..", "a/b", "local:../x", "proj:../h:" + sidA, "proj:" + hash1 + ":../x"} {
		if _, err := Locate(base, bad); err == nil {
			t.Errorf("Locate(%q) = nil error, want rejection", bad)
		}
	}
}

func TestLocate_EmptySelector(t *testing.T) {
	base := t.TempDir()
	if _, err := Locate(base, ""); err == nil {
		t.Error("empty selector should error (no current session for a standalone tool)")
	}
	if _, err := Locate(base, "current"); err == nil {
		t.Error("'current' selector should error for a standalone tool")
	}
}

// TestLocate_ProjRefsResolveWithoutMutatingState is the clean-break contract
// after the legacy-addressability fix: buckets with legacy (non-Project.ID)
// names and well-formed names are BOTH addressable by explicit proj: refs,
// and resolving either never mutates the on-disk state it reads — the
// doctor stays a read-only forensics tool even over legacy layouts.
func TestLocate_ProjRefsResolveWithoutMutatingState(t *testing.T) {
	base := t.TempDir()
	legacyBucket := stateHomeBucket(base, "0123456789abcdef")
	newBucket := stateHomeBucket(base, "project-new-0123456789")
	writeSession(t, legacyBucket, sidA)
	writeSession(t, newBucket, sidB)
	legacyPath := filepath.Join(legacyBucket, "sessions", sidA+".transcript.jsonl")
	before, err := os.ReadFile(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(legacyPath)
	if err != nil {
		t.Fatal(err)
	}

	got, err := Locate(base, "proj:0123456789abcdef:"+sidA)
	if err != nil {
		t.Fatalf("legacy project ref must resolve: %v", err)
	}
	if got.ProjectID != "0123456789abcdef" || got.SessionID != sidA || got.TranscriptPath != legacyPath {
		t.Fatalf("legacy ref resolved project/session/path = %q/%q/%q", got.ProjectID, got.SessionID, got.TranscriptPath)
	}
	got, err = Locate(base, "proj:project-new-0123456789:"+sidB)
	if err != nil {
		t.Fatalf("new project/session did not resolve: %v", err)
	}
	if got.ProjectID != "project-new-0123456789" || got.SessionID != sidB {
		t.Fatalf("resolved project/session = %q/%q", got.ProjectID, got.SessionID)
	}

	after, err := os.ReadFile(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	afterInfo, err := os.Stat(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, before) || !afterInfo.ModTime().Equal(info.ModTime()) {
		t.Fatal("legacy doctor fixture changed")
	}
}

// TestLocate_ProjRefTraversalTokensRejected pins that the relaxed project-id
// policy refuses exactly the traversal shapes: path separators, the dot
// components, empty, and NUL. Everything else is a directory name the sweep
// may legitimately enumerate.
func TestLocate_ProjRefTraversalTokensRejected(t *testing.T) {
	base := t.TempDir()
	writeSession(t, stateHomeBucket(base, hash1), sidA)
	for _, bad := range []string{
		"proj:../h:" + sidA,
		"proj:..:" + sidA,
		"proj:.:" + sidA,
		"proj:a/b:" + sidA,
		"proj:a\\b:" + sidA,
		"proj:a\x00b:" + sidA,
		"proj::" + sidA,
	} {
		if _, err := Locate(base, bad); err == nil {
			t.Errorf("Locate(%q) = nil error, want traversal rejection", bad)
		}
	}
}

// Buckets whose names fail the shared agent ref grammar omit TranscriptRef
// while remaining addressable via bare id and explicit proj: selector.
func TestLocate_NonConsumableBucketsOmitRefButSelectorAddresses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		bucket string
	}{
		{"legacy hex", "0123456789abcdef"},
		{"colon-named", "a:b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			writeSession(t, stateHomeBucket(base, tc.bucket), sidA)
			first, err := Locate(base, sidA)
			if err != nil {
				t.Fatalf("bare-id Locate into %s bucket: %v", tc.name, err)
			}
			if first.TranscriptRef != "" || first.ProjectID != tc.bucket {
				t.Fatalf("first = {Ref:%q ProjectID:%q}, want empty ref and %q", first.TranscriptRef, first.ProjectID, tc.bucket)
			}
			second, err := Locate(base, "proj:"+tc.bucket+":"+sidA)
			if err != nil {
				t.Fatalf("explicit proj ref must address %s bucket: %v", tc.name, err)
			}
			if second.TranscriptPath != first.TranscriptPath || second.ProjectID != first.ProjectID {
				t.Errorf("round trip moved: first=%+v second=%+v", first, second)
			}
		})
	}
}

// A proj: ref naming a bucket that is not among the enumerated ones is an
// explicit not-found error, not a silent empty result.
func TestLocate_ProjRefUnknownHash(t *testing.T) {
	base := t.TempDir()
	writeSession(t, stateHomeBucket(base, hash1), sidA) // projects/ exists, but hash2 does not
	if _, err := Locate(base, "proj:"+hash2+":"+sidA); err == nil {
		t.Fatal("proj ref to an unenumerated/missing bucket should error")
	}
}

// hash3 is a third slug-form project id (readable portion + the 10-character
// base62 suffix identifier.Project mints), for fixtures that need three
// buckets so a not-found error's scanned-bucket count is distinguishable from
// "one".
const hash3 = "Project-three-0123456789"

// The daemon runs every session with its state dir set to the session's
// project bucket directory (see userdirs.StateHomeForBucketDir), so a
// forensic sweep handed that base must still see every sibling bucket under
// the state root, and a miss must say where it looked, not come back empty.
// These tests pin that sweep for both surfaces that share this package — the
// `evener doctor` CLI and the in-process doctor_evener tool.

// newTwoBucketState lays out a state home with two project buckets (hash1,
// hash2) — the smallest fixture that can hide a session in a sibling bucket.
func newTwoBucketState(t *testing.T) (stateHome, bucketA, bucketB string) {
	t.Helper()
	stateHome = t.TempDir()
	return stateHome, stateHomeBucket(stateHome, hash1), stateHomeBucket(stateHome, hash2)
}

// writeListedSession writes one minimal session whose ListSessions row is
// deterministic: a plain header and meta stamped now, no turns, no jobs
// events.
func writeListedSession(t *testing.T, dir, sid string) {
	t.Helper()
	now := time.Now()
	writeSessionsFixtureSession(t, dir, sid,
		transcript.Header{CreatedAt: now, Model: "m"}, nil, schema.SessionMeta{Model: "m"}, nil, now)
}

// TestLocate_BucketDirBase_BareIDSweepsSiblingBuckets proves a bare id
// resolves from one project bucket into a sibling bucket of the same state
// root — the exact shape the doctoring diagnosis hit when a bare-id locate
// silently missed a session living in a sibling project bucket.
func TestLocate_BucketDirBase_BareIDSweepsSiblingBuckets(t *testing.T) {
	_, bucketA, bucketB := newTwoBucketState(t)
	writeSession(t, bucketA, sidA)
	writeSession(t, bucketB, sidB)

	got, err := Locate(bucketB, sidA)
	if err != nil {
		t.Fatalf("Locate from bucket dir %s: %v", bucketB, err)
	}
	if want := filepath.Join(bucketA, "sessions", sidA+".transcript.jsonl"); got.TranscriptPath != want {
		t.Errorf("TranscriptPath = %q, want sibling-bucket path %q", got.TranscriptPath, want)
	}
	if got.ProjectID != hash1 {
		t.Errorf("ProjectID = %q, want %q", got.ProjectID, hash1)
	}
	if want := "proj:" + hash1 + ":" + sidA; got.TranscriptRef != want {
		t.Errorf("TranscriptRef = %q, want %q", got.TranscriptRef, want)
	}
}

// TestLocate_BucketDirBase_ProjSelectorAddressesSibling proves the
// proj:<project-id>:<sid> selector names a sibling bucket when the base is
// itself a project bucket directory.
func TestLocate_BucketDirBase_ProjSelectorAddressesSibling(t *testing.T) {
	_, bucketA, bucketB := newTwoBucketState(t)
	writeSession(t, bucketA, sidA)
	writeSession(t, bucketB, sidB)

	got, err := Locate(bucketB, "proj:"+hash1+":"+sidA)
	if err != nil {
		t.Fatalf("Locate proj ref from bucket dir: %v", err)
	}
	if got.ProjectID != hash1 || got.SessionID != sidA {
		t.Errorf("resolved project/session = %q/%q, want %q/%q", got.ProjectID, got.SessionID, hash1, sidA)
	}
	if want := filepath.Join(bucketA, "sessions", sidA+".transcript.jsonl"); got.TranscriptPath != want {
		t.Errorf("TranscriptPath = %q, want %q", got.TranscriptPath, want)
	}
}

// TestLocate_BucketDirBase_ProjectIDAndRefPopulated proves a successful
// resolution from a project-bucket base carries the real bucket identity —
// project_id and a proj: ref — instead of the override root's empty
// project_id and local: ref. Empty identity on success is what made the
// diagnosis read every cross-bucket answer as "no bucket".
func TestLocate_BucketDirBase_ProjectIDAndRefPopulated(t *testing.T) {
	stateHome := t.TempDir()
	bucketA := stateHomeBucket(stateHome, hash1)
	writeSession(t, bucketA, sidA)

	got, err := Locate(bucketA, sidA)
	if err != nil {
		t.Fatalf("Locate own-bucket session from bucket dir: %v", err)
	}
	if got.ProjectID != hash1 {
		t.Errorf("ProjectID = %q, want %q (the base bucket's own dir name)", got.ProjectID, hash1)
	}
	if want := "proj:" + hash1 + ":" + sidA; got.TranscriptRef != want {
		t.Errorf("TranscriptRef = %q, want %q, not a local: ref", got.TranscriptRef, want)
	}
}

// TestLocateAll_ListsEveryBucketHoldingSession proves the resume sweep's match
// enumeration: every bucket whose session metadata can restore the id, a
// bucket whose transcript is gone, and no matches for an absent id.
func TestLocateAll_ListsEveryBucketHoldingSession(t *testing.T) {
	_, bucketA, bucketB := newTwoBucketState(t)
	writeSession(t, bucketB, sidA)
	writeSession(t, bucketA, sidA)

	matches, err := LocateAll(bucketA, sidA)
	if err != nil {
		t.Fatalf("LocateAll(bare id): %v", err)
	}
	if len(matches) != 2 {
		t.Fatalf("LocateAll(bare id) returned %d matches, want 2: %+v", len(matches), matches)
	}
	found := map[string]bool{matches[0]: true, matches[1]: true}
	if !found[bucketA] || !found[bucketB] {
		t.Errorf("LocateAll(bare id) buckets = %+v, want both %s and %s", matches, bucketA, bucketB)
	}

	if err := os.Remove(filepath.Join(bucketB, "sessions", sidA+".transcript.jsonl")); err != nil {
		t.Fatalf("remove transcript: %v", err)
	}
	matches, err = LocateAll(bucketA, sidA)
	if err != nil {
		t.Fatalf("LocateAll(metadata-only session): %v", err)
	}
	if len(matches) != 2 {
		t.Errorf("LocateAll(metadata-only session) = %+v, want both buckets: restore recreates a missing transcript", matches)
	}

	matches, err = LocateAll(bucketA, sidC)
	if err != nil {
		t.Fatalf("LocateAll(absent id): %v", err)
	}
	if len(matches) != 0 {
		t.Errorf("LocateAll(absent id) = %+v, want no matches", matches)
	}
}

// TestLocate_NotFoundNamesStateRootAndBucketCount proves a miss names the
// state root that was swept and how many buckets it scanned — from both base
// shapes — so "not there" is distinguishable from "looked in one bucket".
func TestLocate_NotFoundNamesStateRootAndBucketCount(t *testing.T) {
	stateHome := t.TempDir()
	bucketA := stateHomeBucket(stateHome, hash1)
	bucketB := stateHomeBucket(stateHome, hash2)
	bucketC := stateHomeBucket(stateHome, hash3)
	writeSession(t, bucketA, sidA)
	writeSession(t, bucketB, sidB)
	// A third, sessionless bucket so the scanned count is 3, not 2.
	if err := os.MkdirAll(bucketC, 0o755); err != nil {
		t.Fatal(err)
	}
	missing := newSessionsTestSID(t)

	for name, base := range map[string]string{
		"state-home base":     stateHome,
		"project-bucket base": bucketA,
	} {
		_, err := Locate(base, missing)
		if err == nil {
			t.Fatalf("%s: want not-found error, got nil", name)
		}
		if !strings.Contains(err.Error(), "under "+stateHome) {
			t.Errorf("%s: error should name the state root %s, got: %v", name, stateHome, err)
		}
		if !strings.Contains(err.Error(), "(3 buckets scanned)") {
			t.Errorf("%s: error should say how many buckets were scanned, got: %v", name, err)
		}
	}
}

// TestLocate_SweepsBucketsByDirectoryNotName proves bucket enumeration keys
// on actual directories, not on the project-id naming scheme: a bucket dir
// whose name is not a valid Project.ID (a legacy pure-hash dir, as the
// clean-break fixture uses) is still swept. A session that exists there is
// findable by bare id — a forensic tool must see what is on disk.
func TestLocate_SweepsBucketsByDirectoryNotName(t *testing.T) {
	stateHome := t.TempDir()
	// "0123456789abcdef": no readable-portion/suffix split, so
	// identifier.ValidateProjectID rejects it.
	legacyBucket := stateHomeBucket(stateHome, "0123456789abcdef")
	writeSession(t, legacyBucket, sidA)

	got, err := Locate(stateHome, sidA)
	if err != nil {
		t.Fatalf("Locate into non-validated bucket dir name: %v", err)
	}
	if got.ProjectID != "0123456789abcdef" {
		t.Errorf("ProjectID = %q, want the actual directory name %q", got.ProjectID, "0123456789abcdef")
	}
	if want := filepath.Join(legacyBucket, "sessions", sidA+".transcript.jsonl"); got.TranscriptPath != want {
		t.Errorf("TranscriptPath = %q, want %q", got.TranscriptPath, want)
	}
}

// TestListSessions_BucketDirBase_SweepsSiblingsAndPopulatesBucket proves the
// sessions enumeration from a project-bucket base lists sibling buckets' rows
// and stamps every row with its real bucket, so a batch study sees the whole
// state root and can group by project.
func TestListSessions_BucketDirBase_SweepsSiblingsAndPopulatesBucket(t *testing.T) {
	_, bucketA, bucketB := newTwoBucketState(t)
	writeListedSession(t, bucketA, sidA)
	writeListedSession(t, bucketB, sidB)

	res, err := ListSessions(context.Background(), bucketA, SessionsOpts{})
	if err != nil {
		t.Fatalf("ListSessions from bucket dir: %v", err)
	}
	if len(res.Sessions) != 2 {
		t.Fatalf("sessions = %d rows (%+v), want 2 — the sweep must cross sibling buckets", len(res.Sessions), res.Sessions)
	}
	byBucket := map[string]string{}
	for _, row := range res.Sessions {
		byBucket[row.Bucket] = row.SessionID
	}
	if byBucket[hash1] != sidA || byBucket[hash2] != sidB {
		t.Errorf("rows by bucket = %v, want %q in %q and %q in %q", byBucket, sidA, hash1, sidB, hash2)
	}
}

// TestListSessions_UnknownBucketIsExplicitError proves a --bucket filter that
// matches no bucket is an explicit not-found error naming the state root and
// scan breadth — never a silently empty list, which is indistinguishable
// from "no sessions exist".
func TestListSessions_UnknownBucketIsExplicitError(t *testing.T) {
	stateHome, bucketA, bucketB := newTwoBucketState(t)
	writeSession(t, bucketA, sidA)
	writeSession(t, bucketB, sidB)

	_, err := ListSessions(context.Background(), stateHome, SessionsOpts{Bucket: "no-such-bucket-0123456789"})
	if err == nil {
		t.Fatal("unknown bucket filter: want explicit not-found error, got nil (silent empty list)")
	}
	if !strings.Contains(err.Error(), "under "+stateHome) {
		t.Errorf("error should name the state root %s, got: %v", stateHome, err)
	}
	if !strings.Contains(err.Error(), "(2 buckets scanned)") {
		t.Errorf("error should say how many buckets were scanned, got: %v", err)
	}
}

// TestListSessions_BucketDirBase_BucketFilterAddressesSibling proves the
// bucket argument accepts real bucket directory names and scopes to a
// sibling bucket even when the base is itself a project bucket directory.
func TestListSessions_BucketDirBase_BucketFilterAddressesSibling(t *testing.T) {
	_, bucketA, bucketB := newTwoBucketState(t)
	writeListedSession(t, bucketA, sidA)
	writeListedSession(t, bucketB, sidB)

	res, err := ListSessions(context.Background(), bucketA, SessionsOpts{Bucket: hash2})
	if err != nil {
		t.Fatalf("ListSessions scoped to sibling bucket %s: %v", hash2, err)
	}
	if len(res.Sessions) != 1 || res.Sessions[0].SessionID != sidB {
		t.Fatalf("bucket %s rows = %+v, want just %s", hash2, res.Sessions, sidB)
	}
	if res.Sessions[0].Bucket != hash2 {
		t.Errorf("row Bucket = %q, want %q", res.Sessions[0].Bucket, hash2)
	}
}

// TestLocate_TrailingSlashStateDirStillSweepsSiblings proves a trailing
// separator on a project-bucket state dir — the spelling `--state-dir
// "$DIR/"` produces — does not defeat the up-walk to the state home and
// resurface the silent single-bucket miss.
func TestLocate_TrailingSlashStateDirStillSweepsSiblings(t *testing.T) {
	_, bucketA, bucketB := newTwoBucketState(t)
	writeSession(t, bucketA, sidA)
	writeSession(t, bucketB, sidB)

	got, err := Locate(bucketB+string(filepath.Separator), sidA)
	if err != nil {
		t.Fatalf("Locate from trailing-slash bucket dir: %v", err)
	}
	if want := filepath.Join(bucketA, "sessions", sidA+".transcript.jsonl"); got.TranscriptPath != want {
		t.Errorf("TranscriptPath = %q, want sibling-bucket path %q", got.TranscriptPath, want)
	}
	if got.ProjectID != hash1 {
		t.Errorf("ProjectID = %q, want %q", got.ProjectID, hash1)
	}
}

// TestLocate_PhantomBucketDirPathIsSingleBucketMiss proves a nonexistent
// bucket-dir spelling under a real projects dir is not promoted to the state
// root: no sibling sweep, just the ordinary single-path miss. Sweeping
// siblings from a path that never existed would report sessions a
// nonexistent base cannot contain.
func TestLocate_PhantomBucketDirPathIsSingleBucketMiss(t *testing.T) {
	stateHome, bucketA, _ := newTwoBucketState(t)
	writeSession(t, bucketA, sidA)
	phantom := filepath.Join(stateHome, "evener", "projects", "missing")

	_, err := Locate(phantom, sidA)
	if err == nil {
		t.Fatal("a session in a sibling bucket must not resolve from a phantom bucket-dir path")
	}
	if !strings.Contains(err.Error(), "under "+phantom) {
		t.Errorf("miss should name the phantom path, got: %v", err)
	}
	if !strings.Contains(err.Error(), "(1 bucket scanned)") {
		t.Errorf("miss should be the ordinary single-path miss, not a sibling sweep, got: %v", err)
	}
}

func TestParseSelector(t *testing.T) {
	tests := []struct {
		in       string
		wantHash string
		wantSID  string
		wantErr  bool
	}{
		{in: sidA, wantSID: sidA},
		{in: "local:" + sidA, wantSID: sidA},
		{in: "proj:" + hash1 + ":" + sidA, wantHash: hash1, wantSID: sidA},
		// A legacy- or foreign-named bucket directory is addressable by the
		// refs Locate itself emits for it; only traversal shapes are rejected.
		{in: "proj:0123456789abcdef:" + sidA, wantHash: "0123456789abcdef", wantSID: sidA},
		// Colons are legal in directory names, so the sid boundary in a ref
		// is the last colon, not the first.
		{in: "proj:a:b:" + sidA, wantHash: "a:b", wantSID: sidA},
		{in: "", wantErr: true},
		{in: "current", wantErr: true},
		{in: "proj:onlyonepart", wantErr: true},    // missing the :<id>
		{in: "proj::" + sidA, wantErr: true},       // empty hash
		{in: "proj:" + hash1 + ":", wantErr: true}, // empty sid
		{in: "local:", wantErr: true},
		{in: "../escape", wantErr: true},
		{in: "a/b", wantErr: true},
		{in: "has.dot", wantErr: true},
		// The relaxed project-id policy must still refuse everything that
		// could turn the token into a path component escape.
		{in: "proj:../h:" + sidA, wantErr: true},
		{in: "proj:..:" + sidA, wantErr: true},
		{in: "proj:.:" + sidA, wantErr: true},
		{in: "proj:a/b:" + sidA, wantErr: true},
		{in: "proj:a\\b:" + sidA, wantErr: true},
		{in: "proj:a\x00b:" + sidA, wantErr: true},
	}
	for _, tt := range tests {
		got, err := parseSelector(tt.in)
		if tt.wantErr {
			if err == nil {
				t.Errorf("parseSelector(%q) = %+v, want error", tt.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseSelector(%q) error: %v", tt.in, err)
			continue
		}
		if got.projectID != tt.wantHash || got.sid != tt.wantSID {
			t.Errorf("parseSelector(%q) = {projectID:%q sid:%q}, want {projectID:%q sid:%q}",
				tt.in, got.projectID, got.sid, tt.wantHash, tt.wantSID)
		}
	}
}

// TestSessionIDGrammarCarriesNoColon pins the property the last-colon proj:
// parse leans on: a session id is exactly the base62 payload, so it can never
// contain a colon and the final colon of a ref is always the sid boundary.
func TestSessionIDGrammarCarriesNoColon(t *testing.T) {
	if strings.ContainsAny(sidA, ":") {
		t.Fatalf("fixture sid %q contains a colon", sidA)
	}
	// Same length, one payload char swapped for a colon: rejection proves the
	// colon is what fails, not the length.
	colonized := strings.Replace(sidA, "l", ":", 1)
	if identifier.ValidateSessionID(colonized) == nil {
		t.Errorf("ValidateSessionID(%q) accepted a colon inside the payload", colonized)
	}
	for i := range sidA {
		if identifier.ValidateSessionID(sidA[:i]+":"+sidA[i:]) == nil {
			t.Errorf("ValidateSessionID accepted a colon inserted at %d", i)
		}
	}
}

func TestResolveStateBase(t *testing.T) {
	t.Run("precedence", func(t *testing.T) {
		t.Setenv("EVENER_STATE_DIR", "/env/evenerstate")
		t.Setenv("XDG_STATE_HOME", "/env/xdg")
		if got, err := ResolveStateBase("/flag/dir"); err != nil || got != "/flag/dir" {
			t.Errorf("flag should win: got %q, %v", got, err)
		}
		if got, err := ResolveStateBase(""); err != nil || got != "/env/evenerstate" {
			t.Errorf("EVENER_STATE_DIR should win over XDG: got %q, %v", got, err)
		}
		t.Setenv("EVENER_STATE_DIR", "")
		if got, err := ResolveStateBase(""); err != nil || got != "/env/xdg" {
			t.Errorf("XDG_STATE_HOME should be used when EVENER_STATE_DIR empty: got %q, %v", got, err)
		}
	})
	t.Run("no state home", func(t *testing.T) {
		t.Setenv("EVENER_STATE_DIR", "")
		t.Setenv("XDG_STATE_HOME", "")
		t.Setenv("HOME", "home")
		if got, err := ResolveStateBase(""); !errors.Is(err, userdirs.ErrNoStateHome) || got != "" {
			t.Errorf("got %q, %v, want ErrNoStateHome", got, err)
		}
		if got, err := ResolveStateBase("/flag/dir"); err != nil || got != "/flag/dir" {
			t.Errorf("an explicit --state-dir needs no home: got %q, %v", got, err)
		}
	})
	t.Run("default fallback", func(t *testing.T) {
		t.Setenv("EVENER_STATE_DIR", "")
		t.Setenv("XDG_STATE_HOME", "")
		home := t.TempDir()
		t.Setenv("HOME", home)
		got, err := ResolveStateBase("")
		if want := filepath.Join(home, ".local", "state"); err != nil || got != want {
			t.Errorf("default = %q, %v, want %q", got, err, want)
		}
	})
}

// A session's delegates journal is always one beside it in its own bucket,
// whatever its metadata names as the root.
func TestDelegateRootStaysInTheSessionsDirectory(t *testing.T) {
	for root, want := range map[string]string{
		"":              "self",
		"root":          "root",
		"..":            "self",
		"../../b/s/sid": "self",
		"/abs":          "self",
	} {
		if got := delegateRootFromMeta(schema.SessionMeta{JobTreeRootSessionID: root}, "self"); got != want {
			t.Errorf("root %q resolves to %q, want %q", root, got, want)
		}
	}
}
