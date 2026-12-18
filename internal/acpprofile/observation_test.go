package acpprofile

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTurnObservationFollowsResolvedProfile(t *testing.T) {
	root := t.TempDir()
	p := Profile{ID: "fixture", Command: filepath.Join(root, "vendor"), Args: []string{"private-argument"}, env: []string{"KEY"}}
	if err := os.WriteFile(p.Command, []byte("fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	o := p.TurnObservation(root)
	o.RecordLoginRequired(true)
	if !p.TurnObservation(root).LoginRequired() {
		t.Fatal("missing observation")
	}
	if p.TurnObservation(t.TempDir()).LoginRequired() {
		t.Fatal("refusal leaked across hosts")
	}
	for _, change := range []func(*Profile){func(q *Profile) { q.ID = "other" }, func(q *Profile) { q.Args = nil }, func(q *Profile) { q.env = nil }} {
		q := p
		change(&q)
		if q.TurnObservation(root).LoginRequired() {
			t.Fatal("refusal leaked across profiles")
		}
	}
	stamp := time.Unix(1000, 0)
	if err := os.Chtimes(p.Command, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if p.TurnObservation(root).LoginRequired() {
		t.Fatal("refusal leaked to changed executable")
	}
	o.RecordLoginRequired(false)
	if o.LoginRequired() {
		t.Fatal("success did not clear refusal")
	}
}

// TestFingerprintTracksTheAgentBytes pins cache invalidation for an in-place
// agent upgrade: the connector path is unchanged, but the operator's package
// manager replaced the bytes behind it, so the cached check and advertised
// options no longer describe the launch.
func TestFingerprintTracksTheAgentBytes(t *testing.T) {
	root := t.TempDir()
	command, agent := filepath.Join(root, "connector"), filepath.Join(root, "agent")
	for _, path := range []string{command, agent} {
		if err := os.WriteFile(path, []byte("installed"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	p := Profile{ID: "codex", Command: command, agentPath: agent}
	before := p.Fingerprint()
	if err := os.WriteFile(agent, []byte("upgraded in place with more bytes"), 0700); err != nil {
		t.Fatal(err)
	}
	if got := p.Fingerprint(); got == before {
		t.Fatal("an in-place agent upgrade left the fingerprint unchanged")
	}
	// A native recipe pixel: agent and command are the same file and no second
	// stat may make the fingerprint disagree with itself across calls.
	native := Profile{ID: "opencode", Command: command, agentPath: command}
	if native.Fingerprint() != native.Fingerprint() {
		t.Fatal("fingerprint is not stable for a native recipe")
	}
}
