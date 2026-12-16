package schema

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSessionLayoutPaths(t *testing.T) {
	state := filepath.Join("state", "dir")
	sessions := filepath.Join(state, "sessions")
	tests := []struct {
		name string
		got  string
		want string
	}{
		{"sessions dir", SessionsDir(state), sessions},
		{"transcript", SessionTranscriptPath(state, "sess_a"), filepath.Join(sessions, "sess_a.transcript.jsonl")},
		{"meta", SessionMetaPath(state, "sess_a"), filepath.Join(sessions, "sess_a.meta.json")},
		{"api log", SessionAPILogPath(state, "sess_a"), filepath.Join(sessions, "sess_a.api.jsonl")},
		{"event log", SessionLogPath(state, "sess_a"), filepath.Join(sessions, "sess_a.log.jsonl")},
		{
			"delegates journal",
			SessionDelegateJournalPath(state, "sess_a"),
			filepath.Join(sessions, "sess_a", "delegates.jsonl"),
		},
		{"session work dir", SessionWorkDir(state, "sess_a"), filepath.Join(sessions, "sess_a")},
		{
			"unpersisted session work dir",
			SessionWorkDir("", "sess_a"),
			filepath.Join(os.TempDir(), "evener-jobs", "sess_a"),
		},
	}
	for _, tc := range tests {
		if tc.got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, tc.got, tc.want)
		}
	}
}

func TestSessionArtifactSuffixesCoverEveryFlatFile(t *testing.T) {
	have := map[string]bool{}
	for _, s := range SessionArtifactSuffixes {
		have[s] = true
	}
	for _, p := range []string{
		SessionTranscriptPath("s", "x"), SessionMetaPath("s", "x"),
		SessionAPILogPath("s", "x"), SessionLogPath("s", "x"),
		SessionMetaPath("s", "x") + ".lock",
	} {
		base := filepath.Base(p)
		found := false
		for suffix := range have {
			if len(base) > len(suffix) && base[len(base)-len(suffix):] == suffix {
				found = true
			}
		}
		if !found {
			t.Errorf("%s has no suffix in SessionArtifactSuffixes", base)
		}
	}
}

// A state directory reached through a symlink resolves to one physical
// artifacts root whichever spelling its caller holds, so the hub's advertised
// root and an agent's saved file links agree.
func TestSessionArtifactsDirResolvesStateDir(t *testing.T) {
	realState := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(realState); err == nil {
		realState = resolved
	}
	link := filepath.Join(t.TempDir(), "state-link")
	if err := os.Symlink(realState, link); err != nil {
		t.Skipf("symlink unsupported on this platform: %v", err)
	}
	want := filepath.Join(realState, "sessions", "034MXwo6BpPH0QQCgdICSf", "artifacts")
	for _, stateDir := range []string{realState, link} {
		got, err := SessionArtifactsDir(stateDir, "034MXwo6BpPH0QQCgdICSf")
		if err != nil {
			t.Fatalf("SessionArtifactsDir(%q): %v", stateDir, err)
		}
		if got != want {
			t.Fatalf("SessionArtifactsDir(%q) = %q, want %q", stateDir, got, want)
		}
	}
}
