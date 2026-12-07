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
