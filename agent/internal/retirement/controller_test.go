package retirement

import (
	"errors"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/clock"
)

type fakeRoot struct{ id string }

// Commit and Abort must validate claim identity independently of pointer equality.
func TestRejectsInvalidClaimIdentity(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"commit", "abort"} {
		for _, invalid := range []string{"nil", "copy", "controller", "root", "generation", "committed", "finished"} {
			t.Run(operation+"/"+invalid, func(t *testing.T) {
				c, err := NewController(time.Hour, clock.Real(), Hooks[*fakeRoot, *struct{}, struct{}]{})
				if err != nil {
					t.Fatal(err)
				}
				root := &fakeRoot{id: "root"}
				if err := c.AttachRoot(root); err != nil {
					t.Fatal(err)
				}
				claim, _, err := c.TryClaim(true)
				if err != nil || claim == nil {
					t.Fatalf("claim: %v %v", claim, err)
				}
				candidate := claim
				c.mu.Lock()
				switch invalid {
				case "nil":
					candidate = nil
				case "copy":
					copied := *claim
					candidate = &copied
				case "controller":
					claim.owner = nil
				case "root":
					claim.root = nil
				case "generation":
					claim.generation++
				case "committed":
					claim.committed = true
				case "finished":
					claim.finished = true
				}
				c.mu.Unlock()
				if operation == "commit" {
					err = c.Commit(candidate)
				} else {
					err = c.Abort(candidate, "prepare_failed")
				}
				if !errors.Is(err, ErrUnavailable) {
					t.Fatalf("accepted %s claim: %v", invalid, err)
				}
				if got := c.Snapshot().Phase; got != "preparing" {
					t.Fatalf("invalid claim changed phase: %q", got)
				}
				if _, err := c.BeginMutation(root.id, "input"); !errors.Is(err, ErrUnavailable) {
					t.Fatalf("invalid claim reopened admission: %v", err)
				}
			})
		}
	}
}
