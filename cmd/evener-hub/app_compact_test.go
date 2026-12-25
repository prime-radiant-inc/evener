package hub

import (
	"context"
	"errors"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// TestThreadActionAvailableFollowsItsOwnCapability pins the action-to-capability
// map: each action is available exactly when its own capability is set, and an
// unknown action is never available.
func TestThreadActionAvailableFollowsItsOwnCapability(t *testing.T) {
	actions := []struct {
		action string
		set    func(*appwire.ThreadCapabilities)
	}{
		{"send", func(c *appwire.ThreadCapabilities) { c.Send = true }},
		{"steer", func(c *appwire.ThreadCapabilities) { c.Steer = true }},
		{"interrupt", func(c *appwire.ThreadCapabilities) { c.Interrupt = true }},
		{"compact", func(c *appwire.ThreadCapabilities) { c.Compact = true }},
		{"clear", func(c *appwire.ThreadCapabilities) { c.Clear = true }},
		{"fork", func(c *appwire.ThreadCapabilities) { c.ForkFromTurn = true }},
		{"shutdown", func(c *appwire.ThreadCapabilities) { c.Shutdown = true }},
		{"model", func(c *appwire.ThreadCapabilities) { c.ChangeModel = true }},
		{"vision-model", func(c *appwire.ThreadCapabilities) { c.ChangeVisionModel = true }},
		{"rename", func(c *appwire.ThreadCapabilities) { c.Rename = true }},
		{"queue", func(c *appwire.ThreadCapabilities) { c.Queue = true }},
		{"goal", func(c *appwire.ThreadCapabilities) { c.Goal = true }},
		{"shared-notes", func(c *appwire.ThreadCapabilities) { c.SharedNotes = true }},
	}
	for _, tc := range actions {
		t.Run(tc.action, func(t *testing.T) {
			var only appwire.ThreadCapabilities
			tc.set(&only)
			if !threadActionAvailable(only, tc.action) {
				t.Fatalf("%s unavailable although its capability is set", tc.action)
			}
			if threadActionAvailable(appwire.ThreadCapabilities{}, tc.action) {
				t.Fatalf("%s available with no capabilities", tc.action)
			}
			for _, other := range actions {
				if other.action != tc.action && threadActionAvailable(only, other.action) {
					t.Fatalf("%s available from the %s capability alone", other.action, tc.action)
				}
			}
		})
	}
	var all appwire.ThreadCapabilities
	for _, tc := range actions {
		tc.set(&all)
	}
	if threadActionAvailable(all, "unknown-action") {
		t.Fatal("an unknown action was reported available")
	}
}

func TestEnsureThreadActionAvailableGatesCompactOnCapability(t *testing.T) {
	ctx := context.Background()
	source := &scriptedAppSource{id: "local", thread: appwire.Thread{}}

	err := ensureThreadActionAvailable(ctx, source, "local:id", "", "compact")
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != appwire.CodeUnavailable {
		t.Fatalf("compact without the capability = %v, want an unavailable wire error", err)
	}

	source.thread.Evener.Capabilities.Compact = true
	if err := ensureThreadActionAvailable(ctx, source, "local:id", "", "compact"); err != nil {
		t.Fatalf("compact with the capability refused: %v", err)
	}
}

func TestCompactThreadWithResumeRefusesAMissingSource(t *testing.T) {
	err := compactThreadWithResume(context.Background(), hubcore.WebConfig{}, appsource.NewRegistry(), appwire.ThreadCompactStartParams{Ref: "missing:id"})
	if !errors.Is(err, appsource.ErrSourceNotFound) {
		t.Fatalf("compact on a missing source = %v, want ErrSourceNotFound", err)
	}
}

func TestCompactThreadWithResumeReturnsTheSourceRefusal(t *testing.T) {
	registry := appsource.NewRegistry()
	registry.Add(&scriptedAppSource{id: "local", thread: appwire.Thread{Evener: appwire.EvenerThread{Capabilities: appwire.ThreadCapabilities{Compact: true}}}})

	err := compactThreadWithResume(context.Background(), hubcore.WebConfig{}, registry, appwire.ThreadCompactStartParams{Ref: appwire.Ref{SourceID: "local", ThreadID: "id"}.String()})
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != appwire.CodeUnavailable {
		t.Fatalf("compact refused by the source = %v, want its unavailable wire error", err)
	}
}

type plainError string

func (e plainError) Error() string { return string(e) }

func TestIsSessionUnavailableErrorMatchesOnlyTheSessionUnavailableWireError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"plain error", plainError("session unavailable"), false},
		{"session unavailable", appwire.SessionUnavailable("gone"), true},
		{"other unavailable", appwire.Unavailable("action"), false},
		{"invalid params", appwire.InvalidParams("bad"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isSessionUnavailableError(tc.err); got != tc.want {
				t.Fatalf("isSessionUnavailableError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
