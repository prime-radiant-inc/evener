package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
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
			path := transcriptPath(bucket, id)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(`{"kind":"header","format_version":2,"session_id":"`+id+`"}`+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.WriteFile(filepath.Join(l.root, "evener", "projects", "not-a-dir"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	return l
}

func TestResolveTranscriptSelectors(t *testing.T) {
	l := newSelectorLayout(t)
	for _, tc := range []struct {
		selector          string
		wantPath, wantRef string
		wantErr           bool
	}{
		{"", transcriptPath(l.current, l.currentSession), encodeRef("", l.currentSession), false},
		{"current", transcriptPath(l.current, l.currentSession), encodeRef("", l.currentSession), false},
		{"local:" + l.local, transcriptPath(l.current, l.local), encodeRef("", l.local), false},
		{"proj:" + selectorOtherProject + ":" + l.remote, transcriptPath(l.other, l.remote), encodeRef(selectorOtherProject, l.remote), false},
		{"local:" + l.absent, "", "", true},
		{"proj:" + selectorOtherProject + ":" + l.absent, "", "", true},
		{l.local, transcriptPath(l.current, l.local), encodeRef("", l.local), false},
		{l.remote, transcriptPath(l.other, l.remote), encodeRef(selectorOtherProject, l.remote), false},
		{l.shared, "", "", true},
		{l.absent, "", "", true},
		{"../bad", "", "", true},
		{"bad token", "", "", true},
		{"local:", "", "", true},
	} {
		path, ref, err := resolveTranscript(tc.selector, l.current, l.currentSession)
		if (err != nil) != tc.wantErr {
			t.Errorf("resolveTranscript(%q) err = %v, wantErr %v", tc.selector, err, tc.wantErr)
			continue
		}
		if err == nil && (path != tc.wantPath || ref != tc.wantRef) {
			t.Errorf("resolveTranscript(%q) = %q, %q, want %q, %q", tc.selector, path, ref, tc.wantPath, tc.wantRef)
		}
	}

	flat := filepath.Join(l.root, "flat")
	if _, _, err := resolveTranscript("proj:"+selectorOtherProject+":"+l.remote, flat, l.currentSession); err == nil {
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
	if _, _, err := resolveTranscript(l.absent, l.current, l.currentSession); !errors.Is(err, globErr) {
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
		{"proj:" + selectorOtherProject + ":" + l.local, false, l.other, l.local, scopeAllProjects, false},
		{l.local, false, l.current, l.local, scopeCurrentProject, false},
		{l.absent, false, l.current, l.absent, scopeCurrentProject, false},
		{l.remote, false, l.other, l.remote, scopeAllProjects, false},
		{l.shared, false, "", "", "", true},
		{"bad token", false, "", "", "", true},
		{"local:", false, "", "", "", true},
		{"local:not-a-session-id", false, "", "", "", true},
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
	if got := stateHomeFor(l.current); got != l.root {
		t.Errorf("stateHomeFor = %q, want %q", got, l.root)
	}
	for _, malformed := range []string{filepath.Join(l.root, "flat"), filepath.Join(l.root, "other", "projects", "x")} {
		if got := stateHomeFor(malformed); got != "" {
			t.Errorf("stateHomeFor(%q) = %q, want none", malformed, got)
		}
	}
	buckets, err := enumerateBuckets(l.root)
	if err != nil || len(buckets) != 2 {
		t.Errorf("enumerateBuckets = %v, %v, want the two project buckets", buckets, err)
	}
	if _, err := enumerateBuckets("["); err == nil {
		t.Error("enumerateBuckets accepted a malformed glob root")
	}
}

func TestResolvedSessionMetaPrefersTheLiveSession(t *testing.T) {
	l := newSelectorLayout(t)
	deps := &toolDeps{stateDir: l.current, sessionID: l.currentSession, currentMeta: func() schema.SessionMeta {
		return schema.SessionMeta{ID: l.currentSession, Name: "live"}
	}}
	if meta := resolvedSessionMeta(deps, transcriptPath(l.current, l.currentSession), encodeRef("", l.currentSession)); meta.Name != "live" {
		t.Errorf("live session meta = %+v", meta)
	}
	if meta := resolvedSessionMeta(deps, transcriptPath(l.current, l.absent), encodeRef("", l.absent)); meta.ID != l.absent {
		t.Errorf("fallback meta = %+v, want an ID-only record", meta)
	}
}

// Reading a session transcript answers in the format asked for, markdown by
// default, and refuses a format it does not know.
func TestReadSessionTranscriptAnswersInTheRequestedFormat(t *testing.T) {
	l := newSelectorLayout(t)
	deps := &toolDeps{stateDir: l.current, sessionID: l.currentSession}
	ref := encodeRef("", l.currentSession)
	read := func(format string) any {
		t.Helper()
		got, err := execReadSessionTranscript(context.Background(), deps, map[string]any{"transcript_ref": ref, "format": format})
		if err != nil {
			t.Fatalf("format %q: %v", format, err)
		}
		return got
	}

	for _, format := range []string{"", transcriptview.FormatMarkdown} {
		envelope, ok := read(format).(transcriptview.MarkdownEnvelope)
		if !ok || envelope.TranscriptRef != ref || envelope.Format != transcriptview.FormatMarkdown || envelope.Meta.TurnsTotal != 0 || envelope.Content == "" {
			t.Errorf("format %q envelope = %#v", format, envelope)
		}
	}
	if envelope, ok := read(transcriptview.FormatOutline).(transcriptview.OutlineEnvelope); !ok || envelope.TranscriptRef != ref || envelope.Format != transcriptview.FormatOutline || envelope.TurnsTotal != 0 {
		t.Errorf("outline envelope = %#v", envelope)
	}
	if envelope, ok := read(transcriptview.FormatJSONL).(transcriptview.RawEnvelope); !ok || envelope.TranscriptRef != ref || envelope.Format != transcriptview.FormatJSONL || envelope.Meta.LinesReturned != 1 {
		t.Errorf("jsonl envelope = %#v", envelope)
	}
	if _, err := execReadSessionTranscript(context.Background(), deps, map[string]any{"transcript_ref": ref, "format": "future"}); err == nil {
		t.Error("an unknown format was accepted")
	}
}
