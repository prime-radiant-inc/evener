//go:build linux || darwin

package hub

import (
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
)

func TestTranscriptOwnerPeerHub(t *testing.T) {
	for _, args := range [][]string{nil, {"--config", "/other/hub.toml"}, {"--config", "attach"}} {
		if transcriptHubIndependent(args) {
			t.Errorf("accepted a hub that can share projects via state_glob: %q", args)
		}
	}
	if !transcriptHubIndependent([]string{"attach", "--stdio"}) {
		t.Error("attach deferred publication")
	}
}

func TestTranscriptOwnerExplicitResume(t *testing.T) {
	f := newTranscriptFamilyFixture(t)
	dir := f.bucket(transcriptFamilyProjectA)
	id, child := identifier.MustNewSessionID(), identifier.MustNewSessionID()
	f.session(dir, id, schema.SessionMeta{})
	f.session(dir, child, schema.SessionMeta{IsSubagent: true, ParentSessionID: id})
	past := closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(f.root, "projects", "*")))
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args  []string
		bound bool
	}{
		{[]string{"--resume", id, "--state-dir", dir}, true},
		{[]string{"--resume", id, "--state-dir", dir, "--no-default-marketplaces", "--sandbox", "off", "--max-rounds", "24", "prompt"}, true},
		{[]string{"--state-dir", dir, "--resume", id, "--api-log=off", "--no-default-marketplaces", "--disable-memory", "--model", "fake/test", "prompt"}, true},
		{[]string{"--resume", id}, false},
		{[]string{"--resume", id, "--state-dir", dir, "--resume-with", child}, false},
		{[]string{"serve", "--state-dir", dir, "--resume", id}, false},
		{[]string{"hub", "--resume", id, "--state-dir", dir}, false},
		{[]string{"--resume", id, "--state-dir", dir, "--resume", child}, false},
		{[]string{"--state-dir", dir, "--resume", child}, false},
		{[]string{"--state-dir", f.bucket(transcriptFamilyProjectB), "--resume", id}, false},
		{[]string{"--state-dir", dir + "/../" + filepath.Base(dir), "--resume", id}, false},
		{[]string{"--resume", id, "--state-dir", dir, "--unknown"}, false},
		{[]string{"--resume", id, "--state-dir", dir, "--model"}, false},
		{[]string{"--model", "--resume", id, "--state-dir", dir}, false},
		{[]string{"--state-dir", dir, "--resume", identifier.MustNewSessionID()}, false},
	} {
		gotDir, gotID := transcriptResumeTarget(past, append([]string{"renamed"}, tc.args...))
		if tc.bound && (gotDir != dir || gotID != id) || !tc.bound && (gotDir != "" || gotID != "") {
			t.Fatalf("args %q: bound (%q, %q), want bound=%t", tc.args, gotDir, gotID, tc.bound)
		}
	}
}
