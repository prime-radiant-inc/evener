package transcriptsearch

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
)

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
