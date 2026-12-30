package transcripttest

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/shorthash"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/llm"
)

// NewStateHome creates a shared stateHome temp dir for all buckets in a test.
// Returns the stateHome path.
func NewStateHome(t testing.TB) string {
	t.Helper()
	return testfs.CanonicalTempDir(t)
}

// NewBucketUnder creates a new project state dir under the given stateHome.
// Returns the bucket state dir (i.e. <stateHome>/evener/projects/<projectID>).
func NewBucketUnder(t testing.TB, stateHome string) string {
	t.Helper()
	// Use a unique name based on a random temp dir suffix to avoid collisions.
	tmp := t.TempDir()
	projectID := "test-" + shorthash.Sum([]byte(tmp))[:10]
	dir := filepath.Join(stateHome, "evener", "projects", projectID)
	if err := os.MkdirAll(schema.SessionsDir(dir), 0o755); err != nil {
		t.Fatalf("NewBucketUnder: %v", err)
	}
	return dir
}

// NewBucket creates a fresh stateHome and one bucket under it.
func NewBucket(t testing.TB) string {
	t.Helper()
	return NewBucketUnder(t, NewStateHome(t))
}

// pinnedStateHomes remembers the state home each test pinned, so every fixture
// in one test derives the SAME configured root. Two buckets created under two
// different roots would not both be recognized as part of the state tree.
var pinnedStateHomes sync.Map

// PinStateHome points $XDG_STATE_HOME at a directory this test owns and returns
// it. Any fixture that derives this process's configured state root must call
// this first: userdirs.DefaultStateRoot honors an inherited $XDG_STATE_HOME,
// which the agent test runner leaves intact, so an unpinned fixture creates
// buckets in the developer's own state tree and leaves them there. A fixture
// that also writes a fixed bucket name would then read whatever metadata that
// tree already held, making the result depend on the ambient machine.
//
// The pin is per test and idempotent, because one test builds several buckets
// and they all have to live under one configured root.
//
// t.Setenv forbids t.Parallel, so a test calling this must be serial.
func PinStateHome(t *testing.T) string {
	t.Helper()
	name := t.Name()
	if home, ok := pinnedStateHomes.Load(name); ok {
		return home.(string)
	}
	home := testfs.CanonicalTempDir(t)
	t.Setenv("XDG_STATE_HOME", home)
	pinnedStateHomes.Store(name, home)
	t.Cleanup(func() { pinnedStateHomes.Delete(name) })
	return home
}

// NewConfiguredBucket creates a project bucket under this process's configured
// state root, which is the only thing that identifies a directory as part of
// the state tree. It is for cases that exercise inference *inside* a project
// bucket: a bucket under a bare temp directory merely spells the layout and is
// deliberately not treated as one.
//
// The state home is pinned first, so the bucket lands in a tree the test owns
// rather than in whatever home this process inherited.
func NewConfiguredBucket(t *testing.T) string {
	t.Helper()
	PinStateHome(t)
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatalf("configured state root: %v", err)
	}
	projectID := "test-" + shorthash.Sum([]byte(t.TempDir()))[:10]
	dir := filepath.Join(root, "projects", projectID)
	if err := os.MkdirAll(schema.SessionsDir(dir), 0o755); err != nil {
		t.Fatalf("NewConfiguredBucket: %v", err)
	}
	return dir
}

// WriteTranscript creates a minimal transcript file for sessionID in bucket dir.
func WriteTranscript(t *testing.T, bucketDir, sessionID string) {
	t.Helper()
	if err := os.MkdirAll(schema.SessionsDir(bucketDir), 0o755); err != nil {
		t.Fatalf("WriteTranscript mkdir: %v", err)
	}
	path := schema.SessionTranscriptPath(bucketDir, sessionID)
	if err := os.WriteFile(path, []byte(`{"kind":"header"}`+"\n"), 0o644); err != nil {
		t.Fatalf("WriteTranscript write: %v", err)
	}
}

// SessionSpec describes a synthetic session: the stored metadata fields a
// find result reads. UpdatedAt is also the creation time; a zero value means
// now.
type SessionSpec struct {
	ID              string
	Name            string
	Model           string
	ProfileID       string
	OriginalPrompt  string
	WorkingDir      string
	GitOrigin       string
	ParentSessionID string
	DivergenceTurn  int
	IsSubagent      bool
	TurnCount       int
	UpdatedAt       time.Time
}

// SaveSessionSpec writes a SessionMeta built from spec into the bucket's
// sessions dir, without touching the transcript file.
func SaveSessionSpec(t testing.TB, bucketDir string, spec SessionSpec) {
	t.Helper()
	if spec.UpdatedAt.IsZero() {
		spec.UpdatedAt = time.Now().UTC()
	}
	meta := schema.SessionMeta{
		ID:              spec.ID,
		Name:            spec.Name,
		Model:           spec.Model,
		ProfileID:       spec.ProfileID,
		OriginalPrompt:  spec.OriginalPrompt,
		ParentSessionID: spec.ParentSessionID,
		DivergenceTurn:  spec.DivergenceTurn,
		IsSubagent:      spec.IsSubagent,
		TurnCount:       spec.TurnCount,
		CreatedAt:       spec.UpdatedAt,
		UpdatedAt:       spec.UpdatedAt,
		EnvInfo: schema.EnvironmentInfo{
			WorkingDir:   spec.WorkingDir,
			GitOriginURL: spec.GitOrigin,
		},
	}
	if err := schema.SaveSessionMeta(bucketDir, meta); err != nil {
		t.Fatalf("save session spec %s: %v", spec.ID, err)
	}
}

// SeedSessionSpec writes both a one-turn transcript (carrying turnText as
// assistant text so a content scan can match it) and a SessionMeta for spec.
func SeedSessionSpec(t *testing.T, bucketDir string, spec SessionSpec, turnText string) {
	t.Helper()
	SeedTranscript(t, bucketDir, schema.SessionMeta{
		ID: spec.ID, CreatedAt: spec.UpdatedAt, ProfileID: spec.ProfileID, Model: spec.Model,
	}, schema.NewTurn(schema.TurnAssistant, llm.Assistant(turnText)))
	SaveSessionSpec(t, bucketDir, spec)
}
