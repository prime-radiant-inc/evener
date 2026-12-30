package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
)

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

	deps := &toolDeps{stateDir: current, sessionID: "02wMz5TxvEMoJEDTDGOTil"}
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

	deps := &toolDeps{stateDir: current, sessionID: "02wMz5TxvEMoJEDTDGOTil"}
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

	deps := &toolDeps{stateDir: current, sessionID: "02wMz5TxvEMoJEDTDGOTil"}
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

// TestLocateLocalJob_SymlinkedCurrentBucketDirRejected asserts that
// locateLocalJob does not find a job in a bucket whose dir itself is a
// symlink. findLocalJobInProject calls validateLayoutPrefix, which today
// checks only ancestors above the bucket dir — a symlinked bucket dir is
// invisible, and the job journal behind it is read through the symlink.
// A symlinked bucket dir must not expose jobs from outside the state root.
func TestLocateLocalJob_SymlinkedCurrentBucketDirRejected(t *testing.T) {
	t.Parallel()
	sh := transcripttest.NewStateHome(t)
	bucket := transcripttest.NewBucketUnder(t, sh)
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	seedLocalJob(t, bucket, owner, jobID, "/dev/null", "MARKER\n", true)

	// Move the real bucket dir and replace it with a symlink.
	realDir := filepath.Join(t.TempDir(), "real-bucket")
	if err := os.Rename(bucket, realDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, bucket); err != nil {
		t.Fatal(err)
	}

	// locateLocalJob should return an error — the symlinked bucket dir must
	// not be searched.
	_, err := locateLocalJob(bucket, jobID)
	if err == nil {
		t.Fatal("locateLocalJob found a job through a symlinked bucket dir; " +
			"the bucket dir is a symlink and must not be searched")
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
	deps := &toolDeps{stateDir: bucket, sessionID: "02wMz5TxvAAAAAAAAAAAAAA"}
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
